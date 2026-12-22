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
	// failSend and failDelete make the next calls fail; ops records the
	// order of writes ("send:<id>", "delete:<id>").
	failSend   bool
	failDelete bool
	ops        []string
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
	if f.failSend {
		return "", fmt.Errorf("Mailpit returned 500: send refused")
	}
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
	f.ops = append(f.ops, "send:"+id)
	return id, nil
}

func (f *storeMailpit) Delete(_ context.Context, ids []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDelete {
		return fmt.Errorf("Mailpit returned 500: delete refused")
	}
	for _, id := range ids {
		f.ops = append(f.ops, "delete:"+id)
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

const draftPatchBody = `{"subject":"Votre demande","body":{"contentType":"Text","content":"Nouvelle réponse."},` +
	`"toRecipients":[{"emailAddress":{"address":"customer@example.test"}}],"ccRecipients":[],"bccRecipients":[]}`

func newDraft(t *testing.T, do func(string, string, string) (int, map[string]any)) string {
	t.Helper()
	code, draft := do(http.MethodPost, "/v1.0/users/"+box+"/messages/src/createReply", "{}")
	if code != http.StatusCreated {
		t.Fatalf("createReply: %d %v", code, draft)
	}
	return draft["id"].(string)
}

func listedDrafts(t *testing.T, do func(string, string, string) (int, map[string]any)) []map[string]any {
	t.Helper()
	code, out := do(http.MethodGet, "/v1.0/users/"+box+"/mailFolders/drafts/messages", "")
	if code != http.StatusOK {
		t.Fatalf("drafts list: %d %v", code, out)
	}
	var drafts []map[string]any
	for _, v := range out["value"].([]any) {
		drafts = append(drafts, v.(map[string]any))
	}
	return drafts
}

// A message of another mailbox is not found: no read, no change, no move of
// a draft into the intruder's mailbox.
func TestOtherMailboxCannotReadOrChangeAMessage(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	const intruder = "/v1.0/users/intruder@example.test/messages/"
	for name, call := range map[string][3]string{
		"draft content":      {http.MethodPatch, intruder + id, draftPatchBody},
		"draft categories":   {http.MethodPatch, intruder + id, `{"categories":["x"]}`},
		"received read":      {http.MethodPatch, intruder + "src", `{"isRead":true}`},
		"received get":       {http.MethodGet, intruder + "src", ""},
		"received raw":       {http.MethodGet, intruder + "src/$value", ""},
		"draft get":          {http.MethodGet, intruder + id, ""},
		"draft from other":   {http.MethodPatch, "/v1.0/users/customer@example.test/messages/" + id, draftPatchBody},
		"received createRep": {http.MethodPost, intruder + "src/createReply", "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(store.ops)
			if code, out := do(call[0], call[1], call[2]); code != http.StatusNotFound {
				t.Fatalf("got %d %v", code, out)
			}
			if len(store.ops) != before {
				t.Fatalf("writes despite refusal: %v", store.ops[before:])
			}
		})
	}
	drafts := store.withTag("graph-draft")
	if len(drafts) != 1 || !strings.EqualFold(drafts[0].From.Address, box) || hasTag(drafts[0].Tags, "Categorie - x") {
		t.Fatalf("draft changed: %+v", drafts)
	}
	if store.summary["src"].Read {
		t.Fatal("another mailbox marked the message read")
	}
}

// The copy is written before the previous one is deleted.
func TestDraftReplacementCopiesBeforeDeleting(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	old := store.withTag("graph-draft")[0].ID
	if code, _ := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, draftPatchBody); code != http.StatusOK {
		t.Fatalf("patch: %d", code)
	}
	ops := store.ops[len(store.ops)-2:]
	if !strings.HasPrefix(ops[0], "send:") || ops[1] != "delete:"+old {
		t.Fatalf("write order = %v", store.ops)
	}
}

// A failed copy loses nothing: the previous draft stays as it was.
func TestFailedDraftCopyLosesNothing(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	before := store.withTag("graph-draft")[0]
	store.failSend = true
	if code, _ := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, draftPatchBody); code != http.StatusBadGateway {
		t.Fatalf("patch with failing copy: %d", code)
	}
	store.failSend = false
	after := store.withTag("graph-draft")
	if len(after) != 1 || after[0].ID != before.ID || after[0].Subject != before.Subject || len(store.deletes) != 0 {
		t.Fatalf("draft lost or changed: %+v deletes=%v", after, store.deletes)
	}
	if code, got := do(http.MethodGet, "/v1.0/users/"+box+"/messages/"+id, ""); code != http.StatusOK || got["subject"] != "RE: Ma commande" {
		t.Fatalf("draft unreadable: %d %v", code, got)
	}
}

// A failed deletion never shows a draft twice: the newest revision wins in
// listings and reads, and older copies are removed once Mailpit deletes again.
func TestFailedDraftDeletionShowsNoDuplicate(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	store.failDelete = true
	for i, subject := range []string{"Premier", "Second"} {
		body := strings.Replace(draftPatchBody, "Votre demande", subject, 1)
		if code, out := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, body); code != http.StatusOK || out["subject"] != subject {
			t.Fatalf("patch %d: %d %v", i, code, out)
		}
	}
	if stored := store.withTag("graph-draft"); len(stored) != 3 {
		t.Fatalf("expected the three copies to remain while Mailpit refuses deletion, got %d", len(stored))
	}
	drafts := listedDrafts(t, do)
	if len(drafts) != 1 || drafts[0]["id"] != id || drafts[0]["subject"] != "Second" {
		t.Fatalf("listing shows %v", drafts)
	}
	_, thread := do(http.MethodGet, "/v1.0/users/"+box+"/messages?$filter=conversationId%20eq%20'"+drafts[0]["conversationId"].(string)+"'", "")
	if n := len(thread["value"].([]any)); n != 2 {
		t.Fatalf("thread shows %d messages, want source and one draft", n)
	}
	store.failDelete = false
	if code, got := do(http.MethodGet, "/v1.0/users/"+box+"/messages/"+id, ""); code != http.StatusOK || got["subject"] != "Second" {
		t.Fatalf("get: %d %v", code, got)
	}
	if stored := store.withTag("graph-draft"); len(stored) != 1 || stored[0].Subject != "Second" {
		t.Fatalf("stale copies not removed: %+v", stored)
	}
}

// Two concurrent PATCHes of one draft leave exactly one copy, two revisions
// later, and both answer the stable ID.
func TestConcurrentDraftPatchesLeaveOneCopy(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id,
				strings.Replace(draftPatchBody, "Votre demande", fmt.Sprintf("Sujet %d", i), 1))
		}(i)
	}
	wg.Wait()
	stored := store.withTag("graph-draft")
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK || len(stored) != 1 || len(store.deletes) != 2 {
		t.Fatalf("codes=%v drafts=%+v deletes=%v", codes, stored, store.deletes)
	}
	if rev := store.headers[stored[0].ID][draftRevisionHeader]; len(rev) != 1 || rev[0] != "2" {
		t.Fatalf("revision = %v", rev)
	}
}

// The read state of a draft survives a content update.
func TestDraftReplacementKeepsReadState(t *testing.T) {
	store, do := draftFixture(t)
	id := newDraft(t, do)
	if code, _ := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, `{"isRead":true}`); code != http.StatusOK {
		t.Fatalf("mark read: %d", code)
	}
	if code, out := do(http.MethodPatch, "/v1.0/users/"+box+"/messages/"+id, draftPatchBody); code != http.StatusOK || out["isRead"] != true {
		t.Fatalf("patch: %d %v", code, out)
	}
	if stored := store.withTag("graph-draft"); len(stored) != 1 || !stored[0].Read {
		t.Fatalf("read state lost: %+v", stored)
	}
}

// Reply-To takes precedence over the sender, and the draft extends the
// source's References chain.
func TestCreateReplyUsesReplyToAndTheReferencesChain(t *testing.T) {
	store := newStore()
	store.seed(mailpit.MessageSummary{ID: "src", MessageID: "src@example.test", Subject: "Suite",
		From: mailpit.Address{Address: "relay@example.test"}, ReplyTo: []mailpit.Address{{Name: "Client", Address: "customer@example.test"}},
		To: []mailpit.Address{{Address: box}}, Created: time.Now()}, "Texte",
		map[string][]string{"References": {"<root@example.test> <parent@example.test>"}, "In-Reply-To": {"<parent@example.test>"}})
	store.headers["src"]["Message-ID"] = []string{"<src@example.test>"}
	h := New(store, Config{Token: "secret"}).Handler()
	r := httptest.NewRequest(http.MethodPost, "/v1.0/users/"+box+"/messages/src/createReply", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("createReply: %d %s", w.Code, w.Body.String())
	}
	draft := store.withTag("graph-draft")[0]
	if len(draft.To) != 1 || draft.To[0].Address != "customer@example.test" {
		t.Fatalf("recipient = %+v", draft.To)
	}
	headers := store.headers[draft.ID]
	if headers["In-Reply-To"][0] != "<src@example.test>" ||
		headers["References"][0] != "<root@example.test> <parent@example.test> <src@example.test>" {
		t.Fatalf("thread headers = %v", headers)
	}
	// The conversation stays the source's (rooted in its References chain).
	if headers["X-Graph-Conversation-ID"][0] != conversationIDFor("src@example.test", store.headers["src"]) {
		t.Fatalf("conversation = %v", headers["X-Graph-Conversation-ID"])
	}
}

// A source without any usable address answers 400 and stores nothing.
func TestCreateReplyWithoutRecipientIsRefused(t *testing.T) {
	store := newStore()
	store.seed(mailpit.MessageSummary{ID: "src", MessageID: "src@example.test", Subject: "Anonyme",
		To: []mailpit.Address{{Address: box}}, Created: time.Now()}, "Texte", nil)
	h := New(store, Config{Token: "secret"}).Handler()
	r := httptest.NewRequest(http.MethodPost, "/v1.0/users/"+box+"/messages/src/createReply", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest || store.sends != 0 {
		t.Fatalf("got %d sends=%d", w.Code, store.sends)
	}
}
