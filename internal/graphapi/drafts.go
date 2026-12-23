package graphapi

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Kantic-Analytics/mailpit-graphapi/internal/mailpit"
)

// draftIDHeader carries the stable Graph identifier of a draft. Mailpit
// messages are immutable, so a PATCH that changes a draft's content stores a
// replacement copy; the Graph ID survives the replacement, like an Exchange
// immutable ID.
const draftIDHeader = "X-Graph-Draft-ID"

// draftRevisionHeader numbers the successive copies of one draft. When a
// replacement could not delete its predecessor, the highest revision is the
// draft; older copies are hidden and removed on the next resolution.
const draftRevisionHeader = "X-Graph-Draft-Revision"

// draftIDPrefix marks Graph IDs minted by createReply; it only makes them
// recognisable in Mailpit's UI and logs.
const draftIDPrefix = "draft-"

// threadHeaders are copied from a draft to its replacement copy.
var threadHeaders = []string{"In-Reply-To", "References", "X-Graph-Conversation-ID", draftIDHeader}

func newDraftID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return draftIDPrefix + hex.EncodeToString(raw[:]), nil
}

// graphID is the identifier Graph exposes for a stored message: the stable
// draft ID when the message carries one, otherwise the Mailpit database ID.
func graphID(m mailpit.MessageSummary, headers map[string][]string) string {
	if id := strings.TrimSpace(firstHeader(headers, draftIDHeader)); id != "" {
		return id
	}
	return m.ID
}

type draftCopy struct {
	summary  mailpit.MessageSummary
	revision int
}

// newest orders copies of one draft: highest revision, then latest creation.
func newest(copies []draftCopy) {
	sort.SliceStable(copies, func(i, j int) bool {
		if copies[i].revision != copies[j].revision {
			return copies[i].revision > copies[j].revision
		}
		return copies[i].summary.Created.After(copies[j].summary.Created)
	})
}

func revisionOf(headers map[string][]string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(firstHeader(headers, draftRevisionHeader)))
	return n
}

// lockDraft serialises the operations on one Graph ID.
func (s *Server) lockDraft(id string) func() {
	v, _ := s.draftLocks.LoadOrStore(id, &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// resolveID maps a Graph ID to the Mailpit database ID that currently holds
// the message: the same ID for an untouched message, the newest copy for a
// draft whose content a PATCH replaced (matched by its stable draft ID).
// Older copies left by a failed deletion are removed, best effort.
func (s *Server) resolveID(r *http.Request, id string) (string, error) {
	all, err := s.allMessages(r)
	if err != nil {
		return "", err
	}
	var copies []draftCopy
	for _, m := range all {
		if m.ID == id && !hasTag(m.Tags, "graph-draft") {
			return id, nil
		}
		if !hasTag(m.Tags, "graph-draft") {
			continue
		}
		headers, err := s.mp.Headers(r.Context(), m.ID)
		if err != nil {
			return "", err
		}
		if m.ID == id && firstHeader(headers, draftIDHeader) == "" || firstHeader(headers, draftIDHeader) == id {
			copies = append(copies, draftCopy{summary: m, revision: revisionOf(headers)})
		}
	}
	if len(copies) == 0 {
		return "", mailpit.ErrNotFound
	}
	newest(copies)
	for _, stale := range copies[1:] {
		if err := s.mp.Delete(r.Context(), []string{stale.summary.ID}); err != nil {
			s.log.Warn("stale draft copy not deleted", "error", err)
		}
	}
	return copies[0].summary.ID, nil
}

// withoutStaleDraftCopies hides every copy of a draft but the newest from a
// listing, so a failed deletion never shows the same draft twice.
func (s *Server) withoutStaleDraftCopies(r *http.Request, all []mailpit.MessageSummary, headersByID map[string]map[string][]string) ([]mailpit.MessageSummary, error) {
	groups := map[string][]draftCopy{}
	for _, m := range all {
		if !hasTag(m.Tags, "graph-draft") {
			continue
		}
		headers, err := s.mp.Headers(r.Context(), m.ID)
		if err != nil {
			return nil, err
		}
		headersByID[m.ID] = headers
		key := graphID(m, headers)
		groups[key] = append(groups[key], draftCopy{summary: m, revision: revisionOf(headers)})
	}
	stale := map[string]bool{}
	for _, copies := range groups {
		newest(copies)
		for _, c := range copies[1:] {
			stale[c.summary.ID] = true
		}
	}
	if len(stale) == 0 {
		return all, nil
	}
	out := make([]mailpit.MessageSummary, 0, len(all)-len(stale))
	for _, m := range all {
		if !stale[m.ID] {
			out = append(out, m)
		}
	}
	return out, nil
}

// ownedID resolves a Graph ID and refuses, as not found, a message that does
// not belong to the mailbox of the URL in the given folder scope.
func (s *Server) ownedID(r *http.Request, mailbox, id, folder string) (string, error) {
	resolved, err := s.resolveID(r, id)
	if err != nil {
		return "", err
	}
	m, err := s.findSummary(r, resolved)
	if err != nil || !s.matchesFolder(m, mailbox, folder) {
		return "", mailpit.ErrNotFound
	}
	return resolved, nil
}

// itemError answers 404 ErrorItemNotFound for a missing message, like Graph,
// and keeps the generic upstream failure for every other Mailpit error.
func (s *Server) itemError(w http.ResponseWriter, err error) {
	if errors.Is(err, mailpit.ErrNotFound) {
		graphError(w, http.StatusNotFound, "ErrorItemNotFound", "The specified object was not found in the store.")
		return
	}
	s.upstreamError(w, err)
}

// createReply creates a reply draft in the source message's conversation:
// same conversationId, isDraft, Drafts folder, "RE:" subject, the source's
// Reply-To or sender as recipient. Nothing is sent: the copy is stored in
// Mailpit with the graph-draft tag only.
func (s *Server) createReply(w http.ResponseWriter, r *http.Request, mailbox, id string) {
	var input struct {
		Comment string             `json:"comment"`
		Message *graphMessageInput `json:"message"`
	}
	if r.ContentLength != 0 {
		if err := decodeBody(w, r, &input); err != nil {
			return
		}
	}
	sourceID, err := s.resolveID(r, id)
	if err != nil {
		s.itemError(w, err)
		return
	}
	source, err := s.findSummary(r, sourceID)
	if err != nil {
		s.itemError(w, mailpit.ErrNotFound)
		return
	}
	if !s.matchesFolder(source, mailbox, "all") {
		s.itemError(w, mailpit.ErrNotFound)
		return
	}
	headers, err := s.mp.Headers(r.Context(), sourceID)
	if err != nil {
		s.itemError(w, err)
		return
	}
	recipients := source.ReplyTo
	if len(recipients) == 0 {
		recipients = []mailpit.Address{source.From}
	}
	to := make([]mailpit.SendAddress, 0, len(recipients))
	for _, recipient := range recipients {
		if strings.TrimSpace(recipient.Address) != "" {
			to = append(to, mailpit.SendAddress{Name: recipient.Name, Email: recipient.Address})
		}
	}
	if len(to) == 0 {
		graphError(w, http.StatusBadRequest, "ErrorInvalidRecipients", "Source message has no reply recipient")
		return
	}
	// RFC 5322 threading: In-Reply-To names the source, References extends
	// the source's own chain with it.
	messageID := strings.TrimSpace(firstHeader(headers, "Message-ID"))
	if messageID == "" && source.MessageID != "" {
		messageID = "<" + strings.Trim(source.MessageID, "<>") + ">"
	}
	references := strings.TrimSpace(strings.Join(append(strings.Fields(firstHeader(headers, "References")), messageID), " "))
	draftID, err := newDraftID()
	if err != nil {
		s.upstreamError(w, err)
		return
	}
	conversation := conversationIDFor(source.MessageID, headers)
	req := mailpit.SendRequest{
		From: mailpit.SendAddress{Email: mailbox}, To: to, Subject: "RE: " + source.Subject, Text: input.Comment,
		Headers: map[string]string{
			"In-Reply-To": messageID, "References": references,
			"X-Graph-Conversation-ID": conversation, draftIDHeader: draftID,
		},
		Tags: []string{"graph-draft"},
	}
	if m := input.Message; m != nil {
		applyDraftInput(&req, m)
		req.Tags = unique(append(categoryTags(m.Categories), "graph-draft"))
	}
	if _, err := s.mp.Send(r.Context(), req); err != nil {
		s.upstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, draftToGraph(draftID, conversation, req))
}

// applyDraftInput merges the writable Graph fields of a draft.
func applyDraftInput(req *mailpit.SendRequest, m *graphMessageInput) {
	if m.Subject != "" {
		req.Subject = m.Subject
	}
	if m.Body.Content != "" || m.Body.ContentType != "" {
		req.Text, req.HTML = "", ""
		if strings.EqualFold(m.Body.ContentType, "html") {
			req.HTML = m.Body.Content
		} else {
			req.Text = m.Body.Content
		}
	}
	if m.ToRecipients != nil {
		req.To = sendAddresses(m.ToRecipients)
	}
	if m.CcRecipients != nil {
		req.Cc = sendAddresses(m.CcRecipients)
	}
	if m.BccRecipients != nil {
		req.Bcc = emailStrings(m.BccRecipients)
	}
}

func draftToGraph(id, conversation string, req mailpit.SendRequest) map[string]any {
	to := make([]map[string]any, 0, len(req.To))
	for _, a := range req.To {
		to = append(to, graphAddress(mailpit.Address{Name: a.Name, Address: a.Email}))
	}
	cc := make([]map[string]any, 0, len(req.Cc))
	for _, a := range req.Cc {
		cc = append(cc, graphAddress(mailpit.Address{Name: a.Name, Address: a.Email}))
	}
	bcc := make([]map[string]any, 0, len(req.Bcc))
	for _, a := range req.Bcc {
		bcc = append(bcc, graphAddress(mailpit.Address{Address: a}))
	}
	bodyType, body := "text", req.Text
	if req.HTML != "" {
		bodyType, body = "html", req.HTML
	}
	return map[string]any{
		"id": id, "conversationId": conversation, "isDraft": true, "parentFolderId": "drafts",
		"subject": req.Subject, "body": map[string]string{"contentType": bodyType, "content": body},
		"from": graphAddress(mailpit.Address{Address: req.From.Email}), "toRecipients": to, "ccRecipients": cc, "bccRecipients": bcc,
		"categories": categoriesFromTags(req.Tags),
	}
}

// draftPatch holds the PATCH fields a draft accepts on top of isRead and
// categories. A nil field is left unchanged.
type draftPatch struct {
	Subject *string `json:"subject"`
	Body    *struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
	ToRecipients  []graphRecipient `json:"toRecipients"`
	CcRecipients  []graphRecipient `json:"ccRecipients"`
	BccRecipients []graphRecipient `json:"bccRecipients"`
}

func (p draftPatch) changesContent() bool {
	return p.Subject != nil || p.Body != nil || p.ToRecipients != nil || p.CcRecipients != nil || p.BccRecipients != nil
}

// replaceDraft stores the draft's new content as a replacement Mailpit copy
// with the next revision, keeping its thread headers, stable draft ID, tags
// (with categories replaced when given) and read state, then deletes the
// previous copy. The copy is written before the deletion, so a failure never
// loses the draft: a failed copy leaves the previous one untouched, a failed
// deletion leaves an older revision that resolveID and the listings hide and
// remove. The caller holds the draft's lock. Nothing is sent.
func (s *Server) replaceDraft(r *http.Request, mailbox string, current mailpit.MessageSummary, patch draftPatch, categories []string) (string, error) {
	full, err := s.mp.Get(r.Context(), current.ID)
	if err != nil {
		return "", err
	}
	headers, err := s.mp.Headers(r.Context(), current.ID)
	if err != nil {
		return "", err
	}
	tags := current.Tags
	if categories != nil {
		tags = replaceCategoryTags(tags, categories)
	}
	req := mailpit.SendRequest{
		From: mailpit.SendAddress{Email: mailbox}, Subject: full.Subject, Text: full.Text, HTML: full.HTML,
		To: summaryAddresses(full.To), Cc: summaryAddresses(full.Cc), Bcc: addressStrings(full.Bcc),
		Headers: map[string]string{}, Tags: unique(append(tags, "graph-draft")),
	}
	for _, name := range threadHeaders {
		if value := firstHeader(headers, name); value != "" {
			req.Headers[name] = value
		}
	}
	if _, ok := req.Headers[draftIDHeader]; !ok {
		// A draft created by POST /messages keeps its first Mailpit ID as
		// its stable Graph ID once its content is replaced.
		req.Headers[draftIDHeader] = current.ID
	}
	if req.Headers["X-Graph-Conversation-ID"] == "" {
		req.Headers["X-Graph-Conversation-ID"] = conversationIDFor(current.MessageID, headers)
	}
	req.Headers[draftRevisionHeader] = strconv.Itoa(revisionOf(headers) + 1)
	input := &graphMessageInput{ToRecipients: patch.ToRecipients, CcRecipients: patch.CcRecipients, BccRecipients: patch.BccRecipients}
	if patch.Subject != nil {
		input.Subject = *patch.Subject
		req.Subject = *patch.Subject
	}
	if patch.Body != nil {
		input.Body.ContentType, input.Body.Content = patch.Body.ContentType, patch.Body.Content
		if input.Body.ContentType == "" {
			input.Body.ContentType = "text"
		}
	}
	applyDraftInput(&req, input)
	newID, err := s.mp.Send(r.Context(), req)
	if err != nil {
		return "", err
	}
	// The read state is the summary's, captured before the full read above
	// (Mailpit's full-message endpoint marks a message read).
	if err := s.mp.SetRead(r.Context(), newID, current.Read); err != nil {
		s.log.Warn("draft read state not restored", "error", err)
	}
	if err := s.mp.Delete(r.Context(), []string{current.ID}); err != nil {
		// The new revision is stored and wins; the older copy is hidden and
		// removed on the next resolution.
		s.log.Warn("previous draft copy not deleted", "error", err)
	}
	return newID, nil
}

func summaryAddresses(in []mailpit.Address) []mailpit.SendAddress {
	out := make([]mailpit.SendAddress, 0, len(in))
	for _, a := range in {
		out = append(out, mailpit.SendAddress{Name: a.Name, Email: a.Address})
	}
	return out
}

func addressStrings(in []mailpit.Address) []string {
	out := make([]string, 0, len(in))
	for _, a := range in {
		out = append(out, a.Address)
	}
	return out
}
