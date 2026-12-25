package server

import (
	_ "embed"
	"net/http"
)

//go:embed operator.js
var operatorScript []byte

func (h *HTTP) registerOperator(mux *http.ServeMux) {
	mux.HandleFunc("GET /operator", h.operatorPage)
	mux.HandleFunc("GET /operator/passkey.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(operatorScript)
	})
	mux.HandleFunc("POST /operator/logout", h.publicBody(4096, h.operatorLogout))
	mux.HandleFunc("POST /operator/recovery", h.passkeyJSON(h.recoverOperator))
	for _, action := range []struct {
		path     string
		register bool
	}{
		{"login", false},
		{"register", true},
	} {
		mux.HandleFunc("POST /operator/"+action.path+"/begin", h.passkeyJSON(func(w http.ResponseWriter, r *http.Request, body []byte) (any, error) {
			return h.beginPasskey(w, r, body, action.register)
		}))
		mux.HandleFunc("POST /operator/"+action.path+"/finish", h.passkeyJSON(func(w http.ResponseWriter, r *http.Request, body []byte) (any, error) {
			return h.finishPasskey(w, r, body, action.register)
		}))
	}
}

func (h *HTTP) operatorPage(w http.ResponseWriter, r *http.Request) {
	if !operatorGET(w, r) {
		return
	}
	a := h.operator
	base := a.prefix + "/operator"
	page := reviewPage{Title: "Operator access", Operator: true, PasskeyURL: base}
	if a.passkeys == nil {
		page.Message = "Passkeys require the configured HTTPS address with a domain name. Use the operator access token on the review page."
	} else {
		page.ScriptURL = base + "/passkey.js"
		s := a.session(r, h.core.now())
		page.SignedIn = s.secret != "" && s.scope == ""
		if page.SignedIn {
			page.CSRF = s.csrf("/operator/logout", "")
			account, err := a.passkeys.load(r.Context(), h.core.db)
			if err != nil {
				h.reviewError(w, r, err)
				return
			}
			page.Passkeys = account.Keys
		}
	}
	writeReview(w, http.StatusOK, page)
}

func operatorGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", "GET")
	w.WriteHeader(http.StatusMethodNotAllowed)
	return false
}

func (h *HTTP) operatorLogout(w http.ResponseWriter, r *http.Request) {
	if !h.operator.sameOrigin(r) || r.ParseForm() != nil ||
		!h.operator.logout(w, r, h.core.now(), r.PostForm.Get("csrf")) {
		h.reviewError(w, r, problem("forbidden", "sign-out verification failed; reload operator access and try again"))
		return
	}
	http.Redirect(w, r, h.operator.prefix+"/operator", http.StatusSeeOther)
}
