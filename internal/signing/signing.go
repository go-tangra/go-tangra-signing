// Package signing is the signer's side of a submission (US2, US5): the
// signing session (own fields only, FR-010), opening, the signing pipeline
// and declining.
//
// Signing (research D3) checks the request, unlocks the signer's key with
// the PIN (a wrong PIN is counted in its own transaction and nothing is
// signed), then in one transaction holding the submission's row lock:
// re-checks the state (FR-011), stamps the signer's values onto the current
// document version as an incremental update, applies the PAdES approval
// signature (the first signature field carries the visible appearance),
// stores version n+1, marks the signer signed, invites the next signers
// (sequential) or completes the submission and queues the audit-trail job
// (research D9). Any failure rolls back and removes the stored objects.
package signing

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-tangra/go-tangra-signing/v4/internal/apperr"
	"github.com/go-tangra/go-tangra-signing/v4/internal/audit"
	"github.com/go-tangra/go-tangra-signing/v4/internal/authz"
	"github.com/go-tangra/go-tangra-signing/v4/internal/blob"
	"github.com/go-tangra/go-tangra-signing/v4/internal/certs"
	"github.com/go-tangra/go-tangra-signing/v4/internal/events"
	"github.com/go-tangra/go-tangra-signing/v4/internal/fieldvalues"
	"github.com/go-tangra/go-tangra-signing/v4/internal/mail"
	"github.com/go-tangra/go-tangra-signing/v4/internal/metrics"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/incr"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/overlay"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/render"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pdf/sign"
	"github.com/go-tangra/go-tangra-signing/v4/internal/pki"
	"github.com/go-tangra/go-tangra-signing/v4/internal/repo"
	"github.com/go-tangra/go-tangra-signing/v4/internal/rules"
	"github.com/go-tangra/go-tangra-signing/v4/internal/store"
	"github.com/go-tangra/go-tangra-signing/v4/internal/submissions"
)

// Evaluation is the outcome of the conditions and formulas over the
// submission's values (package rules, US6).
type Evaluation struct {
	Hidden   map[string]bool   // field id → not shown (ignored)
	Required map[string]bool   // field id → required now
	Computed map[string]string // field id → server-computed value
}

// Evaluator evaluates the rules; nil means Rules.
type Evaluator func(fields []store.Field, values map[string]string) (Evaluation, error)

// Rules is the default Evaluator: the conditions and formulas of package
// rules (a rule error reads as invalid_rule naming the field).
func Rules(fields []store.Field, values map[string]string) (Evaluation, error) {
	r, err := rules.Evaluate(fields, values)
	if err != nil {
		var re *rules.Error
		if errors.As(err, &re) {
			return Evaluation{}, apperr.InvalidRule.WithField(re.Field)
		}
		return Evaluation{}, err
	}
	return Evaluation{Hidden: r.Hidden, Required: r.Required, Computed: r.Computed}, nil
}

// Limits bound signing input.
type Limits struct {
	MaxPDFBytes   int64 // default 50 MiB
	MaxImageBytes int   // default 1 MiB per image
	MaxFileBytes  int64 // file-field uploads, default MaxPDFBytes
}

// Deps wire the service.
type Deps struct {
	Store   repo.Store
	Blob    blob.Store
	Audit   audit.Recorder
	Subs    *submissions.Service
	Me      *certs.Me
	PKI     *pki.PKI
	Events  events.Emitter
	Metrics *metrics.Metrics
	Rules   Evaluator
	Now     func() time.Time
	Limits  Limits
	// Location is the /Location of signatures (optional).
	Location string
	// Limited reports whether the user exceeded the signing rate (nil = no
	// limit); an error lets the request through.
	Limited func(ctx context.Context, tenantID, userID string) (bool, error)
	// OnCompleted is told after a signature completed a submission (the
	// audit-trail worker's kick).
	OnCompleted func()
	// QESTTL bounds a prepared qualified signature (default 10 min); Origin
	// signs BISS's signedContents when configured.
	QESTTL time.Duration
	Origin *Origin
	// Values seals submitted values and opens prefills (SC-005).
	Values fieldvalues.Box
}

// Service signs.
type Service struct{ d Deps }

// New builds the service.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	if d.Rules == nil {
		d.Rules = Rules
	}
	if d.Limits.MaxPDFBytes <= 0 {
		d.Limits.MaxPDFBytes = 50 << 20
	}
	if d.Limits.MaxImageBytes <= 0 {
		d.Limits.MaxImageBytes = 1 << 20
	}
	if d.Limits.MaxFileBytes <= 0 {
		d.Limits.MaxFileBytes = d.Limits.MaxPDFBytes
	}
	return &Service{d: d}
}

func notFound(err error) error {
	if errors.Is(err, repo.ErrNotFound) {
		return apperr.NotFound
	}
	return err
}

func reasonOf(err error) string {
	if e, ok := apperr.As(err); ok {
		return e.Reason
	}
	return "error"
}

func (s *Service) record(ctx context.Context, subj authz.Subjects, t audit.EventType, id, outcome, reason string, detail map[string]any) {
	audit.Emit(ctx, s.d.Audit, audit.Event{TenantID: subj.TenantID, EventType: t, ActorKind: audit.ActorOf(subj.ActorKind),
		ActorID: subj.ActorID(), SubjectKind: audit.SubjectSigner, SubjectID: id, Outcome: outcome, Reason: reason, Details: detail})
}

// own loads the caller's signer slot; anybody else's is "not found".
func (s *Service) own(ctx context.Context, st repo.Store, subj authz.Subjects, signerID string, lock bool) (store.Submission, []store.Signer, store.Signer, error) {
	if !subj.IsMember() {
		return store.Submission{}, nil, store.Signer{}, apperr.NotFound
	}
	sg, err := st.GetSigner(ctx, subj.TenantID, signerID)
	if err != nil {
		return store.Submission{}, nil, store.Signer{}, notFound(err)
	}
	if sg.UserID != subj.UserID {
		return store.Submission{}, nil, store.Signer{}, apperr.NotFound
	}
	var sub store.Submission
	var all []store.Signer
	if lock {
		sub, all, err = st.LockSubmission(ctx, subj.TenantID, sg.SubmissionID)
	} else {
		sub, all, err = st.GetSubmission(ctx, subj.TenantID, sg.SubmissionID)
	}
	if err != nil {
		return store.Submission{}, nil, store.Signer{}, notFound(err)
	}
	for _, x := range all {
		if x.ID == sg.ID {
			sg = x
		}
	}
	if sub.Status == store.SubmissionDraft {
		return store.Submission{}, nil, store.Signer{}, apperr.NotFound
	}
	return sub, all, sg, nil
}

// refusal returns why the signer cannot act now (FR-011), or nil.
func refusal(sub store.Submission, all []store.Signer, sg store.Signer, now time.Time) error {
	switch {
	case sg.Status == store.SignerSigned:
		return apperr.AlreadySigned
	case sg.Status == store.SignerDeclined:
		return apperr.SignerFinal
	case !sub.Open(now):
		return apperr.SubmissionNotOpen
	case !submissions.Turn(sub, all, sg):
		return apperr.NotYourTurn
	}
	return nil
}

// used identifies the certificate of one signature: the system certificate
// by its id, a qualified (card/USB) certificate by issuer and serial.
type used struct {
	method, certID, issuer, serial string
}

func (u used) same(o store.Signer) bool {
	if o.Status != store.SignerSigned || o.Method != u.method {
		return false
	}
	if u.method == store.MethodLocal {
		return o.CertificateID != nil && *o.CertificateID == u.certID
	}
	return o.CertIssuer == u.issuer && o.CertSerial == u.serial
}

// certRefusal checks a signature against the slot and the caller's other
// slots of the submission: the party may require a method; one person's
// signatures must each use a different certificate; and the system
// certificate stays free for the person's slot that requires it.
func certRefusal(sub store.Submission, all []store.Signer, sg store.Signer, u used) error {
	party := store.PartyOf(sub.Parties, sg.Party)
	if !party.Allows(u.method) {
		return apperr.MethodNotAllowed.WithDetail(map[string]any{"required": party.Method})
	}
	for _, o := range all {
		if o.ID == sg.ID || o.UserID != sg.UserID {
			continue
		}
		other := store.PartyOf(sub.Parties, o.Party)
		if u.same(o) {
			return apperr.CertificateAlreadyUsed.WithDetail(map[string]any{"party": other.Name})
		}
		if u.method == store.MethodLocal && party.Method == "" && !o.Final() && other.Method == store.MethodLocal {
			return apperr.CertificateReserved.WithDetail(map[string]any{"party": other.Name})
		}
	}
	return nil
}

// Slot is one of the caller's signer slots in a submission.
type Slot struct {
	SignerID string
	Party    store.Party
	Status   string
	Position int
	Method   string // the method used, once signed
}

// slotsOf returns the person's slots in signing order.
func slotsOf(sub store.Submission, all []store.Signer, userID string) []Slot {
	var out []Slot
	for _, o := range all {
		if o.UserID == userID {
			out = append(out, Slot{SignerID: o.ID, Party: store.PartyOf(sub.Parties, o.Party), Status: o.Status, Position: o.Position, Method: o.Method})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Position < out[j].Position })
	return out
}

// nextOwn is the person's next slot that can be signed now, or "".
func nextOwn(sub store.Submission, all []store.Signer, done store.Signer) string {
	for _, sl := range slotsOf(sub, all, done.UserID) {
		if sl.SignerID != done.ID && (sl.Status == store.SignerInvited || sl.Status == store.SignerOpened) {
			return sl.SignerID
		}
	}
	return ""
}

// ---------------------------------------------------------------- session

// Session is what the signer's page needs.
type Session struct {
	Submission store.Submission
	Signer     store.Signer
	Fields     []store.Field     // the signer's own fields (with prefills)
	AllFields  []store.Field     // every field, without values (rules)
	Values     map[string]string // prefills and the values of signers who signed
	CertState  string
	LockedTill *time.Time
	CanSign    bool
	Reason     string      // why not, when CanSign is false
	Party      store.Party // the slot's party (required method and hint)
	Slots      []Slot      // the caller's slots in this submission, when more than one
}

// Session returns the caller's signing session.
func (s *Service) Session(ctx context.Context, subj authz.Subjects, signerID string) (Session, error) {
	sub, all, sg, err := s.own(ctx, s.d.Store, subj, signerID, false)
	if err != nil {
		return Session{}, err
	}
	now := s.d.Now()
	known, err := s.known(sub, all)
	if err != nil {
		return Session{}, err
	}
	out := Session{Submission: sub, Signer: sg, Values: map[string]string{}, Party: store.PartyOf(sub.Parties, sg.Party)}
	if slots := slotsOf(sub, all, sg.UserID); len(slots) > 1 {
		out.Slots = slots
	}
	for _, f := range sub.Fields {
		bare := f
		bare.Prefill = ""
		out.AllFields = append(out.AllFields, bare)
		if f.Party == sg.Party {
			own := f
			own.Prefill = known.prefills[f.ID]
			out.Fields = append(out.Fields, own)
		}
	}
	for id, v := range known.values {
		if !strings.HasPrefix(v, blob.TenantPrefix(sub.TenantID)) { // object keys stay private
			out.Values[id] = v
		}
	}
	var cert *store.Certificate
	if c, err := s.d.Store.ActiveSignerCertificate(ctx, subj.TenantID, subj.UserID); err == nil {
		cert = &c
	} else if !errors.Is(err, repo.ErrNotFound) {
		return Session{}, err
	}
	out.CertState, out.LockedTill = certs.State(cert, now)
	if r := refusal(sub, all, sg, now); r != nil {
		out.Reason = reasonOf(r)
	} else {
		out.CanSign = true
	}
	return out, nil
}

// Document opens the current document version for the caller's slot.
func (s *Service) Document(ctx context.Context, subj authz.Subjects, signerID string) (io.ReadCloser, store.DocumentVersion, store.Submission, error) {
	sub, _, _, err := s.own(ctx, s.d.Store, subj, signerID, false)
	if err != nil {
		return nil, store.DocumentVersion{}, store.Submission{}, err
	}
	v, err := s.d.Store.GetVersion(ctx, subj.TenantID, sub.ID, sub.CurrentVersion)
	if err != nil {
		return nil, store.DocumentVersion{}, sub, notFound(err)
	}
	if !blob.InTenant(v.ObjectKey, subj.TenantID) {
		return nil, store.DocumentVersion{}, sub, apperr.NotFound
	}
	rc, err := s.d.Blob.Get(ctx, v.ObjectKey)
	if err != nil {
		return nil, store.DocumentVersion{}, sub, err
	}
	return rc, v, sub, nil
}

// Open marks an invited signer as having opened the document.
func (s *Service) Open(ctx context.Context, subj authz.Subjects, signerID string) error {
	now := s.d.Now()
	return s.d.Store.Tx(ctx, subj.TenantID, func(tx repo.Store) error {
		sub, _, sg, err := s.own(ctx, tx, subj, signerID, true)
		if err != nil {
			return err
		}
		if sg.Status != store.SignerInvited {
			return nil
		}
		sg.Status, sg.OpenedAt = store.SignerOpened, &now
		if err := tx.UpdateSigner(ctx, sg); err != nil {
			return err
		}
		id := sg.ID
		return submissions.Event(ctx, tx, sub.TenantID, sub.ID, &id, subj.UserID, "signer.opened", nil, now)
	})
}

// ---------------------------------------------------------------- sign

// Input is one signing request.
type Input struct {
	Values    map[string]string // field id → value (own text fields)
	Uploads   map[string][]byte // field id → PNG/JPEG or file bytes
	Signature []byte            // drawn/typed signature image (optional)
	PIN       string
	IP        string
	UserAgent string
}

// Result is the outcome of a signing.
type Result struct {
	SignerStatus     string
	SubmissionStatus string
	// NextSignerID is the caller's own next slot of the submission that can
	// be signed now (a person signing twice continues there), or "".
	NextSignerID string
}

// prepared is the validated request against the frozen fields.
type prepared struct {
	fields  []store.Field     // own visible fields
	values  map[string]string // own text values (incl. computed)
	uploads map[string][]byte
}

// knownValues are the opened prefills and the values of signers who signed.
type knownValues struct {
	prefills map[string]string // field id → prefill
	values   map[string]string // prefills overlaid with signed values
}

func (s *Service) known(sub store.Submission, all []store.Signer) (knownValues, error) {
	k := knownValues{prefills: map[string]string{}, values: map[string]string{}}
	for _, f := range sub.Fields {
		if f.Prefill == "" {
			continue
		}
		v, err := s.d.Values.OpenString(f.Prefill, fieldvalues.PrefillAD(sub.ID, f.ID))
		if err != nil {
			return k, err
		}
		k.prefills[f.ID], k.values[f.ID] = v, v
	}
	for _, x := range all {
		if x.Status != store.SignerSigned {
			continue
		}
		vals, err := s.d.Values.OpenMap(x.Values, fieldvalues.SignerAD(x.ID))
		if err != nil {
			return k, err
		}
		for id, v := range vals {
			k.values[id] = v
		}
	}
	return k, nil
}

// check validates values and uploads against the signer's fields and the
// rules (FR-011 last point); hidden fields are ignored.
func (s *Service) check(sub store.Submission, all []store.Signer, sg store.Signer, in Input) (prepared, error) {
	known, err := s.known(sub, all)
	if err != nil {
		return prepared{}, err
	}
	merged := known.values
	own := map[string]store.Field{}
	for _, f := range sub.Fields {
		if f.Party == sg.Party {
			own[f.ID] = f
		}
	}
	for id, v := range in.Values {
		f, ok := own[id]
		if !ok || !submissions.TextValued(f.Type) || !submissions.ValidValue(f, v) {
			return prepared{}, apperr.InvalidValue.WithField(id)
		}
		merged[id] = v
	}
	for id, b := range in.Uploads {
		f, ok := own[id]
		if !ok || submissions.TextValued(f.Type) || f.Type == "signature" {
			return prepared{}, apperr.InvalidValue.WithField(id)
		}
		if f.Type != "file" {
			if len(b) > s.d.Limits.MaxImageBytes || !isImage(b) {
				return prepared{}, apperr.InvalidValue.WithField(id)
			}
		} else if int64(len(b)) > s.d.Limits.MaxFileBytes {
			return prepared{}, apperr.PayloadTooLarge.WithField(id)
		}
	}
	if len(in.Signature) > 0 && (len(in.Signature) > s.d.Limits.MaxImageBytes || !isImage(in.Signature)) {
		return prepared{}, apperr.InvalidValue.WithField("signature")
	}
	ev, err := s.d.Rules(sub.Fields, merged)
	if err != nil {
		return prepared{}, err
	}
	out := prepared{values: map[string]string{}, uploads: map[string][]byte{}}
	for _, f := range sub.Fields {
		if f.Party != sg.Party || ev.Hidden[f.ID] {
			continue
		}
		v := merged[f.ID]
		if c, ok := ev.Computed[f.ID]; ok {
			v = c // a tampered calculated value is replaced (US6)
		}
		if ev.Required[f.ID] && !submissions.Filled(f, v, len(in.Uploads[f.ID]) > 0) {
			return prepared{}, apperr.MissingRequired.WithField(f.ID)
		}
		out.fields = append(out.fields, f)
		if submissions.TextValued(f.Type) && v != "" {
			out.values[f.ID] = v
		}
		if b := in.Uploads[f.ID]; len(b) > 0 {
			out.uploads[f.ID] = b
		}
	}
	return out, nil
}

func isImage(b []byte) bool {
	ct := http.DetectContentType(b)
	return ct == "image/png" || ct == "image/jpeg"
}

func ext(b []byte) string {
	switch http.DetectContentType(b) {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	default:
		return "bin"
	}
}

// Sign signs the caller's slot with their personal certificate.
func (s *Service) Sign(ctx context.Context, subj authz.Subjects, signerID string, in Input) (Result, error) {
	res, err := s.sign(ctx, subj, signerID, in)
	outcome := "ok"
	if err != nil {
		outcome = reasonOf(err)
		s.record(ctx, subj, audit.SignerSign, signerID, audit.OutcomeRefused, outcome, map[string]any{"method": store.MethodLocal})
	}
	s.d.Metrics.Signing(store.MethodLocal, outcome)
	return res, err
}

func (s *Service) sign(ctx context.Context, subj authz.Subjects, signerID string, in Input) (Result, error) {
	now := s.d.Now()
	if s.d.Limited != nil {
		if limited, err := s.d.Limited(ctx, subj.TenantID, subj.UserID); err == nil && limited {
			return Result{}, apperr.RateLimited
		}
	}
	// Fast checks without the lock, so a doomed request never costs a PIN try.
	sub, all, sg, err := s.own(ctx, s.d.Store, subj, signerID, false)
	if err != nil {
		return Result{}, err
	}
	if err := refusal(sub, all, sg, now); err != nil {
		return Result{}, err
	}
	if _, err := s.check(sub, all, sg, in); err != nil {
		return Result{}, err
	}
	if !store.PartyOf(sub.Parties, sg.Party).Allows(store.MethodLocal) {
		return Result{}, apperr.MethodNotAllowed.WithDetail(map[string]any{"required": store.PartyOf(sub.Parties, sg.Party).Method})
	}
	cert, err := s.d.Store.ActiveSignerCertificate(ctx, subj.TenantID, subj.UserID)
	if errors.Is(err, repo.ErrNotFound) {
		return Result{}, apperr.CertificateMissing
	} else if err != nil {
		return Result{}, err
	}
	u := used{method: store.MethodLocal, certID: cert.ID}
	if err := certRefusal(sub, all, sg, u); err != nil {
		return Result{}, err
	}
	key, err := s.d.Me.Unlock(ctx, subj, cert, in.PIN)
	if err != nil {
		if errors.Is(err, apperr.PINInvalid) {
			s.d.Metrics.PINFailure()
		}
		return Result{}, err
	}
	chain, err := s.d.PKI.Chain(ctx, cert)
	if err != nil {
		return Result{}, err
	}

	var c committed
	err = s.d.Store.Tx(ctx, subj.TenantID, func(tx repo.Store) error {
		sub, all, sg, err := s.own(ctx, tx, subj, signerID, true)
		if err != nil {
			return err
		}
		if err := refusal(sub, all, sg, now); err != nil {
			return err
		}
		if err := certRefusal(sub, all, sg, u); err != nil {
			return err
		}
		p, err := s.check(sub, all, sg, in)
		if err != nil {
			return err
		}
		doc, err := s.current(ctx, tx, sub)
		if err != nil {
			return err
		}
		pdf, err := s.apply(doc, p, in.Signature, sg, chain, key, now)
		if err != nil {
			return err
		}
		certID := cert.ID
		c, err = s.commit(ctx, tx, subj, sub, all, sg, finished{pdf: pdf, values: p.values, uploads: p.uploads, signature: in.Signature,
			method: store.MethodLocal, certID: &certID, subject: chain[0].Subject.CommonName, serial: cert.Serial,
			issuer: chain[0].Issuer.CommonName, ip: in.IP, ua: in.UserAgent}, now)
		return err
	})
	if err != nil {
		s.cleanup(ctx, c.objects)
		return Result{}, err
	}
	return s.after(ctx, subj, c, store.MethodLocal), nil
}

// finished is a signature ready to be recorded.
type finished struct {
	pdf                     []byte
	values                  map[string]string
	uploads                 map[string][]byte
	signature               []byte // the drawn/typed signature image
	method                  string
	certID                  *string
	subject, serial, issuer string
	ip, ua                  string
}

// committed is what a recorded signature changed.
type committed struct {
	sub       store.Submission
	signer    store.Signer
	invited   []store.Signer
	completed bool
	next      string   // the signer's own next slot that can be signed now
	objects   []string // stored objects (removed again when the transaction fails)
}

// commit stores version n+1 and the uploads, marks the signer signed and
// invites the next signers or completes the submission (research D3 steps
// 3–4, D9). It runs inside the transaction holding the submission lock.
func (s *Service) commit(ctx context.Context, tx repo.Store, subj authz.Subjects, sub store.Submission, all []store.Signer,
	sg store.Signer, f finished, now time.Time) (committed, error) {
	c := committed{}
	v := sub.CurrentVersion + 1
	vkey := blob.DocumentVersion(sub.TenantID, sub.ID, v)
	sum, err := s.d.Blob.Put(ctx, vkey, bytes.NewReader(f.pdf), int64(len(f.pdf)), "application/pdf")
	if err != nil {
		return c, err
	}
	c.objects = append(c.objects, vkey)
	values := map[string]string{}
	for k, x := range f.values {
		values[k] = x
	}
	for id, b := range f.uploads {
		k := blob.SignerUpload(sub.TenantID, sub.ID, sg.ID, id, ext(b))
		if _, err := s.d.Blob.Put(ctx, k, bytes.NewReader(b), int64(len(b)), "application/octet-stream"); err != nil {
			return c, err
		}
		c.objects = append(c.objects, k)
		values[id] = k
	}
	if len(f.signature) > 0 {
		k := blob.SignerUpload(sub.TenantID, sub.ID, sg.ID, "signature", ext(f.signature))
		if _, err := s.d.Blob.Put(ctx, k, bytes.NewReader(f.signature), int64(len(f.signature)), "application/octet-stream"); err != nil {
			return c, err
		}
		c.objects = append(c.objects, k)
	}
	sid := sg.ID
	if err := tx.AddVersion(ctx, store.DocumentVersion{SubmissionID: sub.ID, Version: v, TenantID: sub.TenantID,
		ObjectKey: vkey, SHA256: sum, Size: int64(len(f.pdf)), SignerID: &sid, CreatedAt: now}); err != nil {
		return c, err
	}
	if values, err = s.d.Values.SealMap(values, fieldvalues.SignerAD(sg.ID)); err != nil {
		return c, err
	}
	sg.Status, sg.Values, sg.Method, sg.CertificateID = store.SignerSigned, values, f.method, f.certID
	sg.CertSubject, sg.CertSerial, sg.CertIssuer = f.subject, f.serial, f.issuer
	sg.IP, sg.UserAgent, sg.SignedAt, sg.NextReminderAt = f.ip, clip(f.ua, 300), &now, nil
	if err := tx.UpdateSigner(ctx, sg); err != nil {
		return c, err
	}
	if err := submissions.Event(ctx, tx, sub.TenantID, sub.ID, &sid, subj.UserID, "signer.signed",
		map[string]any{"method": f.method, "version": v}, now); err != nil {
		return c, err
	}
	for i := range all {
		if all[i].ID == sg.ID {
			all[i] = sg
		}
	}
	sub.CurrentVersion, sub.UpdatedAt = v, now
	if c.completed = submissions.Complete(all); c.completed {
		sub.Status, sub.CompletedAt, sub.FinalVersion = store.SubmissionCompleted, &now, &v
		if err := tx.EnqueueJob(ctx, store.Job{ID: store.NewID(), TenantID: sub.TenantID, Kind: "audit_trail",
			SubmissionID: sub.ID, NextAttemptAt: now, CreatedAt: now}); err != nil {
			return c, err
		}
		if err := submissions.Event(ctx, tx, sub.TenantID, sub.ID, nil, "", "submission.completed", map[string]any{"final_version": v}, now); err != nil {
			return c, err
		}
	} else if c.invited, err = submissions.MarkInvited(ctx, tx, sub, submissions.Due(sub, all), now); err != nil {
		return c, err
	}
	for _, x := range c.invited {
		for i := range all {
			if all[i].ID == x.ID {
				all[i] = x
			}
		}
	}
	c.sub, c.signer, c.next = sub, sg, nextOwn(sub, all, sg)
	return c, tx.UpdateSubmission(ctx, sub)
}

// cleanup removes the objects of a rolled-back signature.
func (s *Service) cleanup(ctx context.Context, objects []string) {
	for _, k := range objects {
		_ = s.d.Blob.Delete(context.WithoutCancel(ctx), k)
	}
}

// after announces a recorded signature (after commit).
func (s *Service) after(ctx context.Context, subj authz.Subjects, c committed, method string) Result {
	s.record(ctx, subj, audit.SignerSign, c.signer.ID, audit.OutcomeOK, "", map[string]any{"method": method, "version": c.sub.CurrentVersion})
	s.d.Events.InboxChanged(ctx, c.sub.TenantID, c.signer.UserID, events.InboxPayload{SignerID: c.signer.ID, SubmissionID: c.sub.ID, State: "signed"})
	if len(c.invited) > 0 {
		quiet := "" // a person continuing with their next slot on the page needs no e-mail
		if c.next != "" {
			quiet = c.signer.UserID
		}
		s.d.Subs.Invite(ctx, c.sub, c.invited, mail.NextSigner, quiet)
	}
	if c.completed && s.d.OnCompleted != nil {
		s.d.OnCompleted()
	}
	return Result{SignerStatus: c.signer.Status, SubmissionStatus: c.sub.Status, NextSignerID: c.next}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// current reads the submission's current document version.
func (s *Service) current(ctx context.Context, st repo.Store, sub store.Submission) ([]byte, error) {
	v, err := st.GetVersion(ctx, sub.TenantID, sub.ID, sub.CurrentVersion)
	if err != nil {
		return nil, err
	}
	rc, err := s.d.Blob.Get(ctx, v.ObjectKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, s.d.Limits.MaxPDFBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > s.d.Limits.MaxPDFBytes {
		return nil, apperr.PayloadTooLarge
	}
	return data, nil
}

// Stamped places the signer's values on doc and returns the stamped bytes
// and the visible signature appearance (shared with the QES flow).
func Stamped(doc []byte, fields []store.Field, values map[string]string, uploads map[string][]byte, signature []byte,
	name, issuer string, at time.Time) ([]byte, *sign.Visible, error) {
	pages, err := incr.Pages(doc)
	if err != nil {
		return nil, nil, err
	}
	res, err := overlay.Build(overlay.Input{Pages: pages, Fields: fields, Values: values, Uploads: uploads,
		Signature: signature, Name: name, Date: at.UTC().Format("2006-01-02 15:04 MST"), Issuer: issuer})
	if err != nil {
		return nil, nil, err
	}
	stamped, err := incr.AddStamps(doc, res.Stamps)
	if err != nil {
		return nil, nil, err
	}
	return stamped, res.Appearance, nil
}

// apply stamps and signs.
func (s *Service) apply(doc []byte, p prepared, signature []byte, sg store.Signer, chain []*x509.Certificate, key crypto.Signer, at time.Time) ([]byte, error) {
	stamped, appearance, err := Stamped(doc, p.fields, p.values, p.uploads, signature, sg.Name, chain[0].Issuer.CommonName, at)
	if err != nil {
		return nil, pdfErr(err)
	}
	out, err := sign.Sign(stamped, sign.Identity{Signer: key, Chain: chain}, sign.Options{
		Name: sg.Name, Reason: "Signed by " + sg.Name, Location: s.d.Location, Time: at, Visible: appearance,
	})
	if err != nil {
		return nil, pdfErr(err)
	}
	return out, nil
}

// pdfErr maps render refusals of user input to the API; the rest stays internal.
func pdfErr(err error) error {
	switch {
	case errors.Is(err, render.ErrImage):
		return apperr.InvalidValue.WithField("image")
	case errors.Is(err, render.ErrBox):
		return apperr.InvalidField
	}
	return err
}

// ---------------------------------------------------------------- decline (US5)

// Decline refuses to sign: the submission is cancelled (FR-014).
func (s *Service) Decline(ctx context.Context, subj authz.Subjects, signerID, reason, ip string) (Result, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len([]rune(reason)) > 500 {
		return Result{}, apperr.Validation.WithField("reason")
	}
	now := s.d.Now()
	var sub store.Submission
	var all []store.Signer
	var sg store.Signer
	err := s.d.Store.Tx(ctx, subj.TenantID, func(tx repo.Store) error {
		var err error
		if sub, all, sg, err = s.own(ctx, tx, subj, signerID, true); err != nil {
			return err
		}
		if sg.Final() {
			return apperr.SignerFinal
		}
		if !sub.Open(now) {
			return apperr.SubmissionNotOpen
		}
		sg.Status, sg.DeclinedAt, sg.DeclineReason, sg.IP, sg.NextReminderAt = store.SignerDeclined, &now, reason, ip, nil
		if err := tx.UpdateSigner(ctx, sg); err != nil {
			return err
		}
		sub.Status, sub.CancelledAt, sub.CancelReason, sub.UpdatedAt = store.SubmissionCancelled, &now, reason, now
		if err := tx.UpdateSubmission(ctx, sub); err != nil {
			return err
		}
		sid := sg.ID
		return submissions.Event(ctx, tx, sub.TenantID, sub.ID, &sid, subj.UserID, "signer.declined", nil, now)
	})
	if err != nil {
		s.record(ctx, subj, audit.SignerDecline, signerID, audit.OutcomeRefused, reasonOf(err), nil)
		return Result{}, err
	}
	s.record(ctx, subj, audit.SignerDecline, signerID, audit.OutcomeOK, "", nil)
	for i := range all {
		if all[i].ID == sg.ID {
			all[i] = sg
		}
	}
	s.d.Subs.Ended(ctx, sub, all, mail.Declined, map[string]string{"document": sub.Name, "signer": sg.Name, "reason": reason}, subj.UserID)
	s.d.Events.Cancelled(ctx, sub.TenantID, events.CancelledPayload{SubmissionID: sub.ID, TemplateID: sub.TemplateID, ReasonCode: events.ReasonDeclined})
	return Result{SignerStatus: sg.Status, SubmissionStatus: sub.Status}, nil
}
