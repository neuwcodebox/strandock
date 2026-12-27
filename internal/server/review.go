package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/neuwcodebox/strandock/internal/protocol"
)

func (h *HTTP) reviewPublicPath(r *http.Request) string {
	return h.operator.prefix + r.URL.EscapedPath()
}

type reviewField struct {
	Label string
	Value string
}
type reviewAttachment struct {
	Path, Size, Hash, Preview string
	PreviewAvailable          bool
}

type reviewPage struct {
	SecretFallback                                       bool
	Blocks                                               []reviewField
	DetailsOpen                                          bool
	Title, Message, CSRF, Execution, Turn, Details, Hint string
	Prompt                                               string
	Fields                                               []reviewField
	Attachments                                          []reviewAttachment
	Choices                                              []reviewChoice
	Questions                                            []reviewQuestion
	Login, Draft, RequestAction, JSONFallback, Success   bool
	Operator, SignedIn                                   bool
	Revision, PasskeyURL, ScriptURL                      string
	Passkeys                                             []operatorPasskey
	BackURL                                              string
	Download                                             bool
	DownloadURL                                          string
}

var reviewTemplate = template.Must(template.New("review").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Strandock · {{.Title}}</title>
<style>
:root { color-scheme:light dark; font:16px/1.5 system-ui,sans-serif; }
body { margin:0; background:Canvas; color:CanvasText; }
main { max-width:48rem; margin:0 auto; padding:2rem 1rem; }
header { font-size:.85rem; color:GrayText; margin-bottom:1rem; }
h1 { margin:.5rem 0 1rem; line-height:1.2; font-size:1.7rem; }
h2 { font-size:1.1rem; margin:1.5rem 0 .5rem; }
dl { margin:0; display:grid; gap:.5rem 1rem; grid-template-columns:minmax(6rem,auto) minmax(0,1fr); }
dt { color:GrayText; }
dd { margin:0; overflow-wrap:anywhere; white-space:pre-wrap; }
pre, textarea, input, select { box-sizing:border-box; width:100%; color:CanvasText; background:Canvas; border:1px solid GrayText; border-radius:.4rem; font:inherit; padding:.65rem; }
pre { white-space:pre-wrap; overflow-wrap:anywhere; margin:.5rem 0; }
textarea { min-height:5rem; }
details { margin:1rem 0; }
label { display:block; font-weight:600; }
fieldset { border:0; padding:0; margin:1rem 0; }
legend { font-weight:600; overflow-wrap:anywhere; }
.muted { color:GrayText; font-size:.9rem; }
.actions { display:flex; flex-wrap:wrap; gap:.6rem; margin:1rem 0; }
button { border:1px solid GrayText; border-radius:.4rem; background:Canvas; color:CanvasText; padding:.65rem 1rem; font:inherit; font-weight:600; cursor:pointer; }
.primary { background:#166534; color:#fff; border-color:#166534; }
.error { border-left:4px solid #c2410c; padding-left:.75rem; overflow-wrap:anywhere; }
@media (max-width:35rem) { dl { display:block; } dt { margin-top:.7rem; } }
</style></head><body><main><header>STRANDOCK / REVIEW</header><h1>{{.Title}}</h1>
{{if .Message}}<p{{if not .Success}} class="error"{{end}}>{{.Message}}</p>{{end}}
{{if and .PasskeyURL (not .Operator)}}<p><a href="{{.PasskeyURL}}">Manage operator access</a></p>{{end}}
{{if .ScriptURL}}
<section data-operator="{{.PasskeyURL}}" aria-label="Passkey access">
{{if not .SignedIn}}<form method="post" data-action="login"><div class="actions"><button class="primary">Sign in with a passkey</button></div></form>{{end}}
{{if .Operator}}
{{if .SignedIn}}<p>Signed in as operator. Return to your review link to make a decision.</p>
<form method="post" action="{{.PasskeyURL}}/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button>Sign out</button></form>{{end}}
<h2>Register a passkey</h2>
<p>Open this page on the device you want to add. Have the operator access token ready, then use your device PIN, fingerprint, or face recognition.</p>
<form method="post" data-action="register">
<label for="device">Device name</label><input id="device" type="text" maxlength="80" required placeholder="e.g. Work laptop">
<label for="register-token">Operator access token</label><input id="register-token" type="password" required autocomplete="off">
<div class="actions"><button>Register passkey</button></div></form>
<details><summary>Recover access or remove a passkey</summary>
<p>Use the operator access token. Each recovery action signs out all operator browsers. Resetting passkeys requires registering one again.</p>
<form method="post" data-action="recovery">
<label for="recovery-token">Operator access token</label><input id="recovery-token" type="password" required autocomplete="off">
{{if .Passkeys}}<label for="passkey">Registered passkey</label><select id="passkey">{{range .Passkeys}}<option value="{{.ID}}">{{.Label}} ({{.Added.Format "2006-01-02 15:04 UTC"}})</option>{{end}}</select>{{end}}
<div class="actions">{{if .Passkeys}}<button value="remove">Remove selected passkey</button>{{end}}<button value="sessions">Sign out all browsers</button><button value="reset">Remove all passkeys</button></div></form>
</details>
{{end}}
<p id="passkey-status" role="status" aria-live="polite"></p>
<noscript><p>Enable JavaScript to use a passkey. You can also use the operator access token on the review page.</p></noscript>
</section><script src="{{.ScriptURL}}" defer></script>
{{end}}
{{if .Login}}
<p>{{if .Download}}Sign in to download this file.{{else}}Sign in to view this request. Approval or a response requires a separate action.{{end}}</p>
<details {{if not .ScriptURL}}open{{end}}><summary>Review with the operator access token</summary>
<form method="post"><label for="token">Operator access token</label>
<input id="token" name="token" type="password" autocomplete="off" required>
<div class="actions"><button name="action" value="review">{{if .Download}}Sign in{{else}}Review request{{end}}</button></div></form></details>
{{end}}
{{if .Fields}}<dl>{{range .Fields}}<dt>{{.Label}}</dt><dd>{{.Value}}</dd>{{end}}</dl>{{end}}
{{if .Prompt}}<h2>Instructions</h2><pre>{{.Prompt}}</pre>{{end}}
{{if .Attachments}}<h2>Attachments</h2>{{range .Attachments}}
<section><h3>{{.Path}}</h3><dl><dt>Size</dt><dd>{{.Size}}</dd><dt>SHA-256</dt><dd>{{.Hash}}</dd></dl>
{{if .PreviewAvailable}}<details><summary>Text preview</summary><pre>{{.Preview}}</pre></details>{{else}}<p class="muted">Content is not displayed. Review the source file separately if needed.</p>{{end}}</section>{{end}}{{end}}
{{range .Blocks}}<h2>{{.Label}}</h2><pre>{{.Value}}</pre>{{end}}
{{if .Details}}<details {{if .DetailsOpen}}open{{end}}><summary>Provider request details</summary><pre>{{.Details}}</pre></details>{{end}}
{{if .Draft}}<form method="post"><input type="hidden" name="csrf" value="{{.CSRF}}"><input type="hidden" name="revision" value="{{.Revision}}">
<div class="actions"><button class="primary" name="action" value="execute">Approve and execute</button><button name="action" value="cancel">Cancel review</button></div></form>
<p class="muted">Approval queues an execution on the selected Worker. Cancel leaves the draft unexecuted.</p>{{end}}
{{if .RequestAction}}<form method="post"><input type="hidden" name="csrf" value="{{.CSRF}}">
<input type="hidden" name="execution" value="{{.Execution}}"><input type="hidden" name="turn" value="{{.Turn}}">
{{range .Questions}}<fieldset><legend>{{.Title}}</legend>{{if .Options}}
<label for="{{.Field}}">Choose an option</label><select name="{{.Field}}" id="{{.Field}}"><option value="">Choose…</option>{{range .Options}}<option value="{{.Index}}">{{.Label}}{{if .Description}} — {{.Description}}{{end}}</option>{{end}}</select>
{{end}}
{{if .Custom}}<label for="{{.TextField}}">{{if .Options}}Or provide another answer{{else}}Answer{{end}}</label>
{{if .Secret}}<input type="password" id="{{.TextField}}" name="{{.TextField}}" autocomplete="off"><p class="muted">The response will be sent to the provider and stored with the request.</p>{{else}}<textarea id="{{.TextField}}" name="{{.TextField}}"></textarea>{{end}}{{end}}
</fieldset>{{end}}
{{if .Questions}}<div class="actions"><button class="primary" name="action" value="questions">Submit answers</button></div>{{end}}
{{if .Choices}}<div class="actions">{{range .Choices}}<button name="action" value="{{.Action}}"{{if .Primary}} class="primary"{{end}}>{{.Label}}</button>{{end}}</div>{{end}}
{{if .JSONFallback}}<details {{if and (not .Choices) (not .Questions)}}open{{end}}><summary>Enter a structured provider response (JSON)</summary>
<p class="muted">Use this only when the request requires a structured response.</p>
<label for="answer">Provider response</label>{{if .SecretFallback}}<input id="answer" name="answer" type="password" autocomplete="off" placeholder="{{.Hint}}"><p class="muted">This response is masked here but is sent to the provider and stored with the request.</p>{{else}}<textarea id="answer" name="answer" placeholder="{{.Hint}}"></textarea>{{end}}
<button name="action" value="json">Submit JSON response</button></details>{{end}}
</form><p class="muted">The response applies to this pending request only.</p>{{end}}
{{if .DownloadURL}}<p><a href="{{.DownloadURL}}">Download file</a></p>{{end}}
{{if .BackURL}}<p><a href="{{.BackURL}}">Return to review</a></p>{{end}}
</main></body></html>`))

func writeReview(w http.ResponseWriter, status int, page reviewPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	policy := "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; style-src 'unsafe-inline'"
	if page.ScriptURL != "" {
		policy += "; script-src 'self'; connect-src 'self'"
	}
	w.Header().Set("Content-Security-Policy", policy)
	// Browser form POSTs can serialize Origin as "null" under no-referrer.
	// Preserve the origin (but never the review URL path) for same-origin forms.
	w.Header().Set("Referrer-Policy", "strict-origin")
	w.WriteHeader(status)
	_ = reviewTemplate.Execute(w, page)
}

func (h *HTTP) reviewError(w http.ResponseWriter, r *http.Request, err error) {
	status, p := httpProblem(err)
	writeReview(w, status, reviewPage{Title: "Review could not be completed", Message: p.Message, BackURL: h.reviewPublicPath(r)})
}

func (h *HTTP) reviewLogin(w http.ResponseWriter, status int, message string) {
	base := h.operator.prefix + "/operator"
	page := reviewPage{Title: "Operator review", Message: message, Login: true, PasskeyURL: base}
	if h.operator.passkeys != nil {
		page.ScriptURL = base + "/passkey.js"
	}
	writeReview(w, status, page)
}

func (h *HTTP) reviewPage(w http.ResponseWriter, r *http.Request, render func(http.ResponseWriter, *http.Request, browserSession)) {
	if !operatorGET(w, r) {
		return
	}
	session := h.operator.session(r, h.core.now())
	if session.secret == "" {
		h.reviewLogin(w, http.StatusOK, "")
		return
	}
	render(w, r, session)
}

func (h *HTTP) reviewSubmit(w http.ResponseWriter, r *http.Request, decide http.HandlerFunc) {
	if !h.operator.sameOrigin(r) {
		h.reviewError(w, r, problem("forbidden", "origin mismatch; use the configured public address"))
		return
	}
	if err := r.ParseForm(); err != nil {
		h.reviewError(w, r, problem("invalid", "invalid review form"))
		return
	}
	if r.PostForm.Get("action") == "review" {
		if !same(r.PostForm.Get("token"), h.cfg.AdminToken) {
			h.reviewLogin(w, http.StatusUnauthorized, "The operator access token is not valid.")
			return
		}
		h.operator.mu.Lock()
		err := h.operator.issueSession(w, r, h.core.now(), true)
		h.operator.mu.Unlock()
		if err != nil {
			h.reviewError(w, r, err)
			return
		}
		http.Redirect(w, r, h.reviewPublicPath(r), http.StatusSeeOther)
		return
	}
	session := h.operator.session(r, h.core.now())
	if session.secret == "" {
		h.reviewLogin(w, http.StatusUnauthorized, "Your review session expired. Sign in, then review and submit your decision again.")
		return
	}
	if !same(r.PostForm.Get("csrf"), session.csrf(r.URL.EscapedPath(), r.PostForm.Get("revision"))) {
		h.reviewError(w, r, problem("forbidden", "review verification failed; reopen the review before submitting"))
		return
	}
	decide(w, r)
}

func (h *HTTP) approvalPage(w http.ResponseWriter, r *http.Request) {
	h.reviewPage(w, r, h.renderReview)
}

func (h *HTTP) approvalSubmit(w http.ResponseWriter, r *http.Request) {
	h.reviewSubmit(w, r, h.decideDraft)
}

func field(label, value, fallback string) reviewField {
	if value == "" {
		value = fallback
	}
	return reviewField{label, value}
}

// The exact content hash is always shown. Small, printable UTF-8 attachments
// may also be inspected as escaped text; binary or larger files are not embedded
// in the page. Bound total preview size regardless of attachment count.
func reviewAttachments(files []protocol.FileInput) []reviewAttachment {
	const singlePreview = 4 << 10
	remaining := 16 << 10
	out := make([]reviewAttachment, 0, len(files))
	for _, f := range files {
		if f.BlobID != "" {
			out = append(out, reviewAttachment{Path: f.Path, Size: fmt.Sprintf("%d bytes", f.Size), Hash: f.SHA256})
			continue
		}
		hash := sha256.Sum256(f.Data)
		item := reviewAttachment{Path: f.Path, Size: fmt.Sprintf("%d bytes", len(f.Data)), Hash: hex.EncodeToString(hash[:])}
		if len(f.Data) <= singlePreview && len(f.Data) <= remaining && utf8.Valid(f.Data) {
			content := string(f.Data)
			printable := true
			for _, r := range content {
				if !unicode.IsPrint(r) && r != '\n' && r != '\r' && r != '\t' {
					printable = false
					break
				}
			}
			if printable {
				item.Preview, item.PreviewAvailable = content, true
				remaining -= len(f.Data)
			}
		}
		out = append(out, item)
	}
	return out
}

func (h *HTTP) renderReview(w http.ResponseWriter, r *http.Request, session browserSession) {
	d, err := h.core.draft(r.Context(), r.PathValue("id"), false)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	revision := d.revision()
	page := reviewPage{Title: "Review execution", CSRF: session.csrf(r.URL.EscapedPath(), revision), Revision: revision, Draft: true, PasskeyURL: h.operator.prefix + "/operator"}
	worker := ""
	if x := d.Start; x != nil {
		worker = x.WorkerID
		page.Prompt = x.Prompt
		page.Fields = []reviewField{
			field("Operation", "Start a new Thread", ""), field("Provider", x.Provider, ""),
			field("Model", x.Model, "Worker default"), field("Reasoning effort", x.Effort, "Worker default"),
			field("Persistent goal", strconv.FormatBool(x.Persistent), ""), field("Notification target", x.Notify, "Default (if configured)"),
			field("Request ID", x.RequestID, ""),
		}
		if x.OfflineUntil != nil {
			page.Fields = append(page.Fields, field("Offline queue deadline", x.OfflineUntil.UTC().Format(time.RFC3339), ""))
		}
		page.Attachments = reviewAttachments(x.Files)
	} else if x := d.Resume; x != nil {
		page.Prompt = x.Prompt
		persistent := "Unchanged"
		if x.Persistent != nil {
			persistent = strconv.FormatBool(*x.Persistent)
		}
		page.Fields = []reviewField{
			field("Operation", "Resume a Thread", ""), field("Thread", x.ThreadID, ""),
			field("Model", x.Model, "Unchanged"), field("Reasoning effort", x.Effort, "Unchanged"),
			field("Persistent goal", persistent, ""), field("Allow missing work files", strconv.FormatBool(x.AllowMissingFiles), ""),
			field("Notification target", x.Notify, "Default (if configured)"), field("Request ID", x.RequestID, ""),
		}
		if current, err := h.core.read(r.Context(), x.ThreadID, "", 0, 1); err == nil {
			worker = current.Thread.WorkerID
			page.Fields = append(page.Fields, field("Thread title", current.Thread.Title, "(Untitled)"), field("Provider", current.Thread.Provider, ""))
		}
	}
	if worker != "" {
		label := worker
		if workers, err := h.core.workers(r.Context()); err == nil {
			for _, w := range workers {
				if w.ID == worker {
					label = w.Name + " (" + w.ID + ")"
					break
				}
			}
		}
		page.Fields = append(page.Fields, field("Worker", label, ""))
	}
	page.Fields = append(page.Fields, field("Draft revision", revision, ""), field("Draft expires (UTC)", d.Expires.UTC().Format(time.RFC3339), ""))
	if d.ExecutionID != "" {
		page.Draft = false
		page.Title = "Execution already submitted"
		page.Success = true
		page.Message = "This draft has already been submitted. No new execution was created."
		page.Fields = append(page.Fields, field("Thread ID", d.ThreadID, ""), field("Execution ID", d.ExecutionID, ""))
	} else if !h.core.now().Before(d.Expires) {
		page.Draft = false
		page.Title = "Execution draft expired"
		page.Message = "Create a new draft before requesting execution."
	}
	writeReview(w, http.StatusOK, page)
}

func (h *HTTP) decideDraft(w http.ResponseWriter, r *http.Request) {
	switch r.PostForm.Get("action") {
	case "cancel":
		d, err := h.core.draft(r.Context(), r.PathValue("id"), false)
		if err != nil {
			h.reviewError(w, r, err)
			return
		}
		if d.ExecutionID != "" {
			writeReview(w, http.StatusOK, reviewPage{Title: "Execution already submitted", Success: true, Message: "Cancel review does not stop an existing execution. Use the interrupt operation if needed."})
			return
		}
		writeReview(w, http.StatusOK, reviewPage{Title: "Review cancelled", Success: true, Message: "No execution was started. The draft remains available until it expires."})
	case "execute":
		d, err := h.core.reviewedDraft(r.Context(), r.PathValue("id"), r.PostForm.Get("revision"))
		if err != nil {
			h.reviewError(w, r, err)
			return
		}
		writeReview(w, http.StatusOK, reviewPage{
			Title: "Execution submitted", Success: true, Message: "The execution was queued. Check the Thread for progress and completion.",
			Fields: []reviewField{field("Thread ID", d.ThreadID, ""), field("Execution ID", d.ExecutionID, "")},
		})
	default:
		h.reviewError(w, r, problem("invalid", "choose an explicit review action"))
	}
}

func (h *HTTP) requestPage(w http.ResponseWriter, r *http.Request) {
	h.reviewPage(w, r, h.renderRequest)
}
func (h *HTTP) requestSubmit(w http.ResponseWriter, r *http.Request) {
	h.reviewSubmit(w, r, h.decideRequest)
}

func (h *HTTP) pendingReview(r *http.Request) (protocol.Thread, protocol.Question, error) {
	view, err := h.core.read(r.Context(), r.PathValue("thread"), "", 0, 1)
	if err != nil {
		return protocol.Thread{}, protocol.Question{}, err
	}
	for _, q := range view.Thread.Questions {
		if q.ID == r.PathValue("question") {
			return view.Thread, q, nil
		}
	}
	return protocol.Thread{}, protocol.Question{}, problem("not_found", "provider request no longer pending")
}

func (h *HTTP) renderRequest(w http.ResponseWriter, r *http.Request, session browserSession) {
	th, q, err := h.pendingReview(r)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	form := providerReview(th.Provider, q)
	summary := summarizeRequest(q, form)
	pretty := boundedReviewJSON(q.Params)
	title := "Review a provider request"
	if len(form.Questions) > 0 {
		title = "Answer provider questions"
	} else if q.Kind == "approval" {
		title = "Review provider approval"
	}
	writeReview(w, http.StatusOK, reviewPage{
		Title: title, Message: form.Unavailable, CSRF: session.csrf(r.URL.EscapedPath(), ""), PasskeyURL: h.operator.prefix + "/operator", RequestAction: form.Unavailable == "",
		Execution: q.ExecutionID, Turn: q.TurnID,
		Details: pretty, DetailsOpen: summary.Open, Blocks: summary.Blocks, Hint: form.Hint, Choices: form.Choices, Questions: form.Questions, JSONFallback: form.JSONFallback, SecretFallback: form.SecretFallback,
		Fields: append([]reviewField{field("Thread", th.Title, th.ID), field("Thread ID", th.ID, ""), field("Provider", th.Provider, ""), field("Request", q.Method, "")}, summary.Fields...),
	})
}

func (h *HTTP) decideRequest(w http.ResponseWriter, r *http.Request) {
	th, q, err := h.pendingReview(r)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	// Check the rendered identity before Control can match an earlier retry.
	if r.PostForm.Get("execution") != q.ExecutionID || r.PostForm.Get("turn") != q.TurnID {
		h.reviewError(w, r, problem("conflict", "provider execution or turn changed; reopen the review"))
		return
	}
	form := providerReview(th.Provider, q)
	answer, err := form.response(r.PostForm, q)
	if err != nil {
		h.reviewError(w, r, err)
		return
	}
	x := protocol.Control{
		ThreadID: th.ID, QuestionID: q.ID, ExecutionID: q.ExecutionID, TurnID: q.TurnID,
		RequestID: fingerprint([]string{"provider-review", r.PostForm.Get("csrf"), th.ID, q.ExecutionID, q.TurnID, q.ID}),
		Answer:    answer,
	}
	kind := "answer"
	if q.Kind == "approval" {
		kind = "approve"
	}
	if err := h.core.Control(r.Context(), kind, x, true); err != nil {
		h.reviewError(w, r, err)
		return
	}
	writeReview(w, http.StatusOK, reviewPage{Title: "Response submitted", Success: true, Message: "Your response was queued for the Worker. Check the Thread for progress and completion."})
}
