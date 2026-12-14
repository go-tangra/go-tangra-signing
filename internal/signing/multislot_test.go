package signing

import (
	"bytes"
	"errors"
	"testing"

	"github.com/go-tangra/go-tangra-signing/v4/internal/apperr"
	"github.com/go-tangra/go-tangra-signing/v4/internal/blob"
	"github.com/go-tangra/go-tangra-signing/v4/internal/mail"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/pdftest"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/verify"
	"github.com/go-tangra/go-tangra-signing/v4/internal/store"
	"github.com/go-tangra/go-tangra-signing/v4/internal/submissions"
)

// slotsTemplate stores a one-page template with a signature field per party.
func (e *env) slotsTemplate(t *testing.T, parties ...store.Party) store.Template {
	t.Helper()
	pdf := pdftest.Contract(1)
	id := store.NewID()
	key := blob.TemplatePDF(tenant, id, store.NewID())
	sum, _ := e.blob.Put(ctx, key, bytes.NewReader(pdf), int64(len(pdf)), "application/pdf")
	tpl := store.Template{ID: id, TenantID: tenant, Name: "Leave " + id, Status: store.TemplateActive, PDFKey: key, PDFSHA256: sum,
		PDFSize: int64(len(pdf)), PDFPages: 1, FileName: "leave.pdf", Parties: parties,
		Version: 1, CreatedAt: e.now, CreatedBy: "sender", UpdatedAt: e.now, UpdatedBy: "sender"}
	for i, p := range parties {
		tpl.Fields = append(tpl.Fields, store.Field{ID: "sig-" + p.Key, Name: p.Name + " signature", Type: "signature", Party: p.Key,
			Page: 1, X: 0.05 + 0.3*float64(i), Y: 0.8, W: 0.25, H: 0.08})
	}
	if err := e.mem.CreateTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	return tpl
}

// sendTo creates and sends a sequential submission and returns the slot
// ids in the order of signers.
func (e *env) sendTo(t *testing.T, tpl store.Template, signers ...submissions.SignerInput) []string {
	t.Helper()
	d, err := e.subs.Create(ctx, user("sender"), submissions.CreateInput{TemplateID: tpl.ID, Mode: store.ModeSequential, Signers: signers})
	if err != nil {
		t.Fatal(err)
	}
	if d, err = e.subs.Send(ctx, user("sender"), d.Submission.ID); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, sg := range d.Signers {
		ids[sg.Party] = sg.ID
	}
	out := make([]string, 0, len(signers))
	for _, sg := range signers {
		out = append(out, ids[sg.Party])
	}
	return out
}

func (e *env) qesSign(t *testing.T, userID, signerID string, card pdftest.RSACard) (Result, error) {
	t.Helper()
	prep, err := e.svc.PrepareQES(ctx, user(userID), signerID, QESInput{Chain: chainB64(card.Chain), Signature: pngBytes(100, 30)})
	if err != nil {
		return Result{}, err
	}
	return e.svc.CompleteQES(ctx, user(userID), signerID, prep.ID, cardSign(t, card, prep.Digest), "10.0.0.2", "test")
}

func (s *sender) countTo(key, to string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for i, k := range s.keys {
		if k == key && s.to[i] == to {
			n++
		}
	}
	return n
}

func localInput() Input {
	return Input{PIN: "123456", Signature: pngBytes(120, 40), IP: "10.0.0.1", UserAgent: "test"}
}

// The manager signs the leave document twice: once with the system
// certificate (any method) and once with the company USB token (QES only).
func TestManagerSignsTwiceWithDifferentCertificates(t *testing.T) {
	e := newEnv(t)
	e.setup(t, "alice", "bob")
	tpl := e.slotsTemplate(t, store.Party{Key: "employee", Name: "Employee"}, store.Party{Key: "manager", Name: "Manager"},
		store.Party{Key: "company", Name: "Company", Method: store.MethodQES, Hint: "company USB token"})
	ids := e.sendTo(t, tpl, submissions.SignerInput{UserID: "alice", Party: "employee"},
		submissions.SignerInput{UserID: "bob", Party: "manager"}, submissions.SignerInput{UserID: "bob", Party: "company"})
	a, m, c := ids[0], ids[1], ids[2]

	if _, err := e.svc.Sign(ctx, user("alice"), a, localInput()); err != nil {
		t.Fatal(err)
	}
	if n := e.mail.countTo(mail.NextSigner, "bob@example.org"); n != 1 {
		t.Fatalf("bob invited once: %d", n)
	}
	s, err := e.svc.Session(ctx, user("bob"), m)
	if err != nil || !s.CanSign || s.Party.Method != "" || len(s.Slots) != 2 || s.Slots[0].SignerID != m || s.Slots[1].SignerID != c ||
		s.Slots[1].Party.Method != store.MethodQES || s.Slots[1].Party.Hint != "company USB token" {
		t.Fatalf("manager session: %+v %v", s, err)
	}
	if s, _ := e.svc.Session(ctx, user("bob"), c); s.CanSign || s.Reason != "not_your_turn" {
		t.Fatalf("company slot before the manager slot: %+v", s)
	}

	res, err := e.svc.Sign(ctx, user("bob"), m, localInput())
	if err != nil || res.NextSignerID != c || res.SubmissionStatus != store.SubmissionInProgress {
		t.Fatalf("manager slot: %+v %v", res, err)
	}
	if n := e.mail.countTo(mail.NextSigner, "bob@example.org"); n != 1 {
		t.Fatalf("no second e-mail while bob continues on the page: %d", n)
	}
	if _, err := e.svc.Sign(ctx, user("bob"), c, localInput()); !errors.Is(err, apperr.MethodNotAllowed) {
		t.Fatalf("system certificate on a USB-token slot: %v", err)
	}
	res, err = e.qesSign(t, "bob", c, pdftest.Card("Bob Company"))
	if err != nil || res.SubmissionStatus != store.SubmissionCompleted || res.NextSignerID != "" {
		t.Fatalf("company slot: %+v %v", res, err)
	}
	sigs, err := verify.Verify(e.finalPDF(t, e.signer(t, c).SubmissionID), verify.Options{})
	if err != nil || len(sigs) != 3 {
		t.Fatalf("three signatures: %d %v", len(sigs), err)
	}
	for _, sg := range sigs {
		if !sg.Intact {
			t.Fatalf("signature not intact: %+v", sg)
		}
	}
}

// Two USB-token slots of one person need two different tokens.
func TestSameTokenCannotSignTwice(t *testing.T) {
	e := newEnv(t)
	tpl := e.slotsTemplate(t, store.Party{Key: "manager", Name: "Manager", Method: store.MethodQES},
		store.Party{Key: "company", Name: "Company", Method: store.MethodQES})
	ids := e.sendTo(t, tpl, submissions.SignerInput{UserID: "bob", Party: "manager"}, submissions.SignerInput{UserID: "bob", Party: "company"})
	first, second := pdftest.Card("Bob Personal"), pdftest.Card("Bob Company")

	if res, err := e.qesSign(t, "bob", ids[0], first); err != nil || res.NextSignerID != ids[1] {
		t.Fatalf("first token: %+v %v", res, err)
	}
	if _, err := e.qesSign(t, "bob", ids[1], first); !errors.Is(err, apperr.CertificateAlreadyUsed) {
		t.Fatalf("same token again: %v", err)
	}
	if res, err := e.qesSign(t, "bob", ids[1], second); err != nil || res.SubmissionStatus != store.SubmissionCompleted {
		t.Fatalf("second token: %+v %v", res, err)
	}
	if a, b := e.signer(t, ids[0]), e.signer(t, ids[1]); a.CertSerial == b.CertSerial {
		t.Fatal("both slots recorded the same certificate")
	}
}

// The system certificate stays free for the slot that requires it, and two
// "any" slots cannot both use it.
func TestSystemCertificateOncePerPerson(t *testing.T) {
	e := newEnv(t)
	e.setup(t, "bob")
	tpl := e.slotsTemplate(t, store.Party{Key: "manager", Name: "Manager"},
		store.Party{Key: "company", Name: "Company", Method: store.MethodLocal})
	ids := e.sendTo(t, tpl, submissions.SignerInput{UserID: "bob", Party: "manager"}, submissions.SignerInput{UserID: "bob", Party: "company"})
	if _, err := e.svc.Sign(ctx, user("bob"), ids[0], localInput()); !errors.Is(err, apperr.CertificateReserved) {
		t.Fatalf("system certificate taken from the slot that needs it: %v", err)
	}
	if _, err := e.qesSign(t, "bob", ids[0], pdftest.Card("Bob")); err != nil {
		t.Fatalf("USB token on the open slot: %v", err)
	}
	if res, err := e.svc.Sign(ctx, user("bob"), ids[1], localInput()); err != nil || res.SubmissionStatus != store.SubmissionCompleted {
		t.Fatalf("system certificate on its slot: %+v %v", res, err)
	}

	open := e.slotsTemplate(t, store.Party{Key: "manager", Name: "Manager"}, store.Party{Key: "company", Name: "Company"})
	ids = e.sendTo(t, open, submissions.SignerInput{UserID: "bob", Party: "manager"}, submissions.SignerInput{UserID: "bob", Party: "company"})
	if _, err := e.svc.Sign(ctx, user("bob"), ids[0], localInput()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Sign(ctx, user("bob"), ids[1], localInput()); !errors.Is(err, apperr.CertificateAlreadyUsed) {
		t.Fatalf("system certificate twice: %v", err)
	}
}
