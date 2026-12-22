package graphapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kantic-Analytics/mailpit-graphapi/internal/mailpit"
)

// storeMailpit is a stateful Mailpit double: messages are created by Send,
// replaced by Send+Delete, and keep their own tags, headers and read state.
type storeMailpit struct {
	mu       sync.Mutex
	next     int
	order    []string
	summary  map[string]mailpit.MessageSummary
	text     map[string]string
	headers  map[string]map[string][]string
	sends    int
	deletes  []string
	getCalls int
}

func newStore() *storeMailpit {
	return &storeMailpit{summary: map[string]mailpit.MessageSummary{}, text: map[string]string{}, headers: map[string]map[string][]string{}}
}

func (f *storeMailpit) seed(m mailpit.MessageSummary, text string, headers map[string][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order = append(f.order, m.ID)
	f.summary[m.ID] = m
	f.text[m.ID] = text
	if headers == nil {
		headers = map[string][]string{}
	}
	headers["Message-ID"] = []string{m.MessageID}
	f.headers[m.ID] = headers
}

func (f *storeMailpit) List(context.Context, int, int) (mailpit.ListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]mailpit.MessageSummary, 0, len(f.order))
	for _, id := range f.order {
		out = append(out, f.summary[id])
	}
	return mailpit.ListResponse{Messages: out, MessagesCount: len(out)}, nil
}

func (f *storeMailpit) Get(_ context.Context, id string) (mailpit.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	m, ok := f.summary[id]
	if !ok {
		return mailpit.Message{}, fmt.Errorf("%w: %s", mailpit.ErrNotFound, id)
	}
	return mailpit.Message{ID: id, MessageID: m.MessageID, From: m.From, To: m.To, Cc: m.Cc, Bcc: m.Bcc,
		ReplyTo: m.ReplyTo, Subject: m.Subject, Text: f.text[id], Tags: m.Tags, Date: m.Created}, nil
}

func (f *storeMailpit) Raw(_ context.Context, id string) ([]byte, error) {
	return []byte("Subject: raw\r\n\r\n" + f.text[id]), nil
}

func (f *storeMailpit) Headers(_ context.Context, id string) (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.headers[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", mailpit.ErrNotFound, id)
	}
	return h, nil
}

func (f *storeMailpit) SetRead(_ context.Context, id string, read bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.summary[id]
	m.Read = read
	f.summary[id] = m
	return nil
}

func (f *storeMailpit) SetTags(_ context.Context, id string, tags []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.summary[id]
	m.Tags = append([]string(nil), tags...)
	f.summary[id] = m
	return nil
}

func (f *storeMailpit) Send(_ context.Context, req mailpit.SendRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.sends++
	id := fmt.Sprintf("mp-%d", f.next)
	addresses := func(in []mailpit.SendAddress) []mailpit.Address {
		out := make([]mailpit.Address, 0, len(in))
		for _, a := range in {
			out = append(out, mailpit.Address{Name: a.Name, Address: a.Email})
		}
		return out
	}
	var bcc []mailpit.Address
	for _, a := range req.Bcc {
		bcc = append(bcc, mailpit.Address{Address: a})
	}
	messageID := "<" + id + "@mailpit.test>"
	f.order = append(f.order, id)
	f.summary[id] = mailpit.MessageSummary{ID: id, MessageID: messageID, From: mailpit.Address{Address: req.From.Email},
		To: addresses(req.To), Cc: addresses(req.Cc), Bcc: bcc, Subject: req.Subject, Created: time.Now(), Tags: append([]string(nil), req.Tags...)}
	f.text[id] = req.Text
	headers := map[string][]string{"Message-ID": {messageID}}
	for k, v := range req.Headers {
		headers[k] = []string{v}
	}
	f.headers[id] = headers
	return id, nil
}

func (f *storeMailpit) Delete(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		delete(f.summary, id)
		delete(f.text, id)
		delete(f.headers, id)
		for i, kept := range f.order {
			if kept == id {
				f.order = append(f.order[:i], f.order[i+1:]...)
				break
			}
		}
		f.deletes = append(f.deletes, id)
	}
	return nil
}

func (f *storeMailpit) Ready(context.Context) error { return nil }

func (f *storeMailpit) withTag(tag string) []mailpit.MessageSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []mailpit.MessageSummary
	for _, id := range f.order {
		if hasTag(f.summary[id].Tags, tag) {
			out = append(out, f.summary[id])
		}
	}
	return out
}

const box = "box@example.test"

func draftFixture(t *testing.T) (*storeMailpit, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	store := newStore()
	store.seed(mailpit.MessageSummary{ID: "src", MessageID: "<src@example.test>", Subject: "Ma commande",
		From: mailpit.Address{Name: "Client", Address: "customer@example.test"}, To: []mailpit.Address{{Address: box}}, Created: time.Now()},
		"Bonjour, où en est ma commande ?", nil)
	store.seed(mailpit.MessageSummary{ID: "other", MessageID: "<other@example.test>", Subject: "Ailleurs",
		From: mailpit.Address{Address: "customer@example.test"}, To: []mailpit.Address{{Address: "elsewhere@example.test"}}, Created: time.Now()},
		"Autre boîte", nil)
	h := New(store, Config{Token: "secret"}).Handler()
	do := func(method, path, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	return store, do
}

func sourceConversation(t *testing.T, do func(string, string, string) (int, map[string]any)) string {
	t.Helper()
	code, src := do(http.MethodGet, "/v1.0/users/"+box+"/messages/src?$select=id,conversationId", "")
	if code != http.StatusOK || src["conversationId"] == "" {
		t.Fatalf("source: %d %v", code, src)
	}
	return src["conversationId"].(string)
}

func TestCreateReplyDraftStaysInTheSourceThread(t *testing.T) {
	store, do := draftFixture(t)
	conversation := sourceConversation(t, do)

	code, draft := do(http.MethodPost, "/v1.0/users/"+box+"/messages/src/createReply", "{}")
	if code != http.StatusCreated {
		t.Fatalf("createReply: %d %v", code, draft)
	}
	id, _ := draft["id"].(string)
	if !strings.HasPrefix(id, draftIDPrefix) || draft["conversationId"] != conversation || draft["isDraft"] != true ||
		draft["parentFolderId"] != "drafts" || draft["subject"] != "RE: Ma commande" {
		t.Fatalf("draft = %v", draft)
	}
	to := draft["toRecipients"].([]any)
	if len(to) != 1 || to[0].(map[string]any)["emailAddress"].(map[string]any)["address"] != "customer@example.test" {
		t.Fatalf("recipient = %v", draft["toRecipients"])
	}
	if got := store.withTag("graph-draft"); len(got) != 1 || !strings.EqualFold(got[0].From.Address, box) {
		t.Fatalf("stored drafts = %+v", got)
	}
	if sent := store.withTag("graph-sent"); len(sent) != 0 {
		t.Fatalf("createReply sent something: %+v", sent)
	}

	// The draft is listed in Drafts only, under its stable ID and thread.
	code, drafts := do(http.MethodGet, "/v1.0/users/"+box+"/mailFolders/drafts/messages", "")
	values := drafts["value"].([]any)
	if code != http.StatusOK || len(values) != 1 || values[0].(map[string]any)["id"] != id ||
		values[0].(map[string]any)["conversationId"] != conversation || values[0].(map[string]any)["isDraft"] != true {
		t.Fatalf("drafts list: %d %v", code, drafts)
	}
	for _, folder := range []string{"inbox", "sentitems"} {
		_, listed := do(http.MethodGet, "/v1.0/users/"+box+"/mailFolders/"+folder+"/messages", "")
		for _, v := range listed["value"].([]any) {
			if v.(map[string]any)["id"] == id {
				t.Fatalf("draft listed in %s", folder)
			}
		}
	}
	// A conversation query finds the source and its draft.
	_, thread := do(http.MethodGet, "/v1.0/users/"+box+"/messages?$filter=conversationId%20eq%20'"+conversation+"'", "")
	if n := len(thread["value"].([]any)); n != 2 {
		t.Fatalf("thread holds %d messages, want source and draft", n)
	}
}

func TestPatchUpdatesDraftContentAndKeepsItsID(t *testing.T) {
	store, do := draftFixture(t)
	conversation := sourceConversation(t, do)
	_, draft := do(http.MethodPost, "/v1.0/users/"+box+"/messages/src/createReply", "")
	id := draft["id"].(string)

	patch := `{"subject":"Votre demande","body":{"contentType":"Text","content":"Bonjour, voici notre réponse."},` +
		`"toRecipients":[{"emailAddress":{"address":"customer@example.test"}}],"ccRecipients":[],"bccRecipients":[],` +
		`"categories":["IA - proposition"]}`
	code, updated := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, patch)
	if code != http.StatusOK || updated["id"] != id || updated["conversationId"] != conversation || updated["isDraft"] != true ||
		updated["subject"] != "Votre demande" || updated["parentFolderId"] != "drafts" {
		t.Fatalf("patch: %d %v", code, updated)
	}
	if cats := updated["categories"].([]any); len(cats) != 1 || cats[0] != "IA - proposition" {
		t.Fatalf("categories = %v", updated["categories"])
	}
	drafts := store.withTag("graph-draft")
	if len(drafts) != 1 || len(store.deletes) != 1 {
		t.Fatalf("draft not replaced exactly once: drafts=%+v deletes=%v", drafts, store.deletes)
	}
	if store.text[drafts[0].ID] != "Bonjour, voici notre réponse." || len(drafts[0].Cc) != 0 || len(drafts[0].Bcc) != 0 ||
		!hasTag(drafts[0].Tags, "Categorie - IA - proposition") {
		t.Fatalf("stored draft = %+v text=%q", drafts[0], store.text[drafts[0].ID])
	}
	if sent := store.withTag("graph-sent"); len(sent) != 0 {
		t.Fatalf("PATCH sent something: %+v", sent)
	}
	// The stable ID still addresses the replaced copy.
	code, again := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, `{"categories":["IA - proposition","Autre"]}`)
	if code != http.StatusOK || again["id"] != id || len(again["categories"].([]any)) != 2 {
		t.Fatalf("second patch: %d %v", code, again)
	}
	code, got := do(http.MethodGet, "/v1.0/users/"+box+"/messages/"+id, "")
	if code != http.StatusOK || got["id"] != id || got["body"].(map[string]any)["content"] != "Bonjour, voici notre réponse." {
		t.Fatalf("get draft: %d %v", code, got)
	}
}

func TestCreateReplyWithoutSourceIsNotFound(t *testing.T) {
	for name, path := range map[string]string{
		"unknown message":       "/v1.0/users/" + box + "/messages/missing/createReply",
		"message of other user": "/v1.0/users/" + box + "/messages/other/createReply",
	} {
		t.Run(name, func(t *testing.T) {
			store, do := draftFixture(t)
			code, out := do(http.MethodPost, path, "{}")
			if code != http.StatusNotFound || out["error"].(map[string]any)["code"] != "ErrorItemNotFound" || store.sends != 0 {
				t.Fatalf("got %d %v sends=%d", code, out, store.sends)
			}
		})
	}
}

func TestPatchRefusesContentOfAReceivedMessage(t *testing.T) {
	store, do := draftFixture(t)
	code, _ := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/src", `{"body":{"contentType":"Text","content":"x"}}`)
	if code != http.StatusBadRequest || store.sends != 0 || len(store.deletes) != 0 {
		t.Fatalf("got %d sends=%d deletes=%v", code, store.sends, store.deletes)
	}
	if store.text["src"] != "Bonjour, où en est ma commande ?" {
		t.Fatalf("received message changed: %q", store.text["src"])
	}
}

func TestPatchUnknownMessageIsNotFound(t *testing.T) {
	_, do := draftFixture(t)
	if code, _ := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/draft-missing", `{"subject":"x"}`); code != http.StatusNotFound {
		t.Fatalf("got %d", code)
	}
}
