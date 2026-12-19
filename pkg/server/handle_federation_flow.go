package server

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/contract"
	"prohibitorum/pkg/federation"
	sessstore "prohibitorum/pkg/session"
)

type federationFlowView struct {
	Provider struct {
		Slug        string `json:"slug"`
		DisplayName string `json:"displayName"`
		Protocol    string `json:"protocol"`
	} `json:"provider"`
	Intent                string    `json:"intent"`
	Step                  string    `json:"step"`
	ProfileURL            string    `json:"profileUrl,omitempty"`
	ProofURL              string    `json:"proofUrl,omitempty"`
	RequiresLocalUsername bool      `json:"requiresLocalUsername"`
	ExpiresAt             time.Time `json:"expiresAt"`
	// Application is the application the sign-in continues to, when the
	// flow's return_to names one.
	Application *contract.LoginApplicationView `json:"application,omitempty"`
}

type federationFlowPrepareBody struct {
	Identity string `json:"identity"`
}

type federationFlowVerifyBody struct {
	LocalUsername string `json:"localUsername,omitempty"`
}

func (s *Server) handleFederationFlowGetHTTP(w http.ResponseWriter, r *http.Request) {
	setFederationFlowHeaders(w)
	view, err := s.readFederationFlow(r)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	writeJSON(w, view)
}

func (s *Server) handleFederationFlowPrepareHTTP(w http.ResponseWriter, r *http.Request) {
	setFederationFlowHeaders(w)
	var body federationFlowPrepareBody
	if err := decodeStrictOperatorJSON(r, &body); err != nil {
		writeAuthErr(w, authn.ErrBadRequest())
		return
	}
	request := s.localFederationAdvanceRequest(r)
	request.Input = federation.ActionInput{Kind: federation.ActionCollectIdentity, Identity: body.Identity}
	view, err := s.federationService.PrepareFlow(r.Context(), request)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	wire, err := s.projectFederationFlow(r.Context(), view)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	writeJSON(w, wire)
}

func (s *Server) handleFederationFlowVerifyHTTP(w http.ResponseWriter, r *http.Request) {
	setFederationFlowHeaders(w)
	var body federationFlowVerifyBody
	if r.ContentLength != 0 {
		if err := decodeStrictOperatorJSON(r, &body); err != nil {
			writeAuthErr(w, authn.ErrBadRequest())
			return
		}
	}
	request := s.localFederationAdvanceRequest(r)
	request.Input = federation.ActionInput{Kind: federation.ActionPublishProof, LocalUsername: body.LocalUsername}
	result, err := s.federationService.VerifyFlow(r.Context(), request)
	if err != nil {
		writeAuthErr(w, err)
		return
	}
	s.writeFederationCompletion(w, r, result, federationCompletionJSON)
}

func (s *Server) readFederationFlow(r *http.Request) (*federationFlowView, error) {
	request := s.localFederationAdvanceRequest(r)
	view, err := s.federationService.ReadFlow(r.Context(), federation.FlowReadRequest{
		FlowID: request.FlowID, BrowserToken: request.BrowserToken, CallbackRoute: request.CallbackRoute,
		AccountID: request.AccountID, SessionID: request.SessionID,
	})
	if err != nil {
		return nil, err
	}
	return s.projectFederationFlow(r.Context(), view)
}

func (s *Server) localFederationAdvanceRequest(r *http.Request) federation.AdvanceRequest {
	request := federation.AdvanceRequest{
		FlowID: chi.URLParam(r, "flow"), CallbackRoute: federation.CallbackRouteLocal,
	}
	if cookie, err := r.Cookie(sessstore.CookieNameFor(s.config, sessstore.FedStateCookieName)); err == nil {
		request.BrowserToken = cookie.Value
	}
	if session := s.linkFlowSession(r, request.FlowID, request.BrowserToken); session != nil && session.Account != nil && session.Data != nil {
		request.AccountID = new(session.Account.ID)
		request.SessionID = session.Data.SessionID
	}
	request.AccountLimitReached = s.browser(r).AtLimit()
	return request
}

// linkFlowSession is the session a federation flow acts as. A link flow
// records the session it was started from, and its later steps (the upstream
// callback, the VRChat verify page) cannot name an account, so that session
// is taken from the browser's signed-in accounts rather than the default
// one. Anything else, or a link session no longer signed in here, falls back
// to the request's selected session; the service then refuses a link whose
// session does not match.
func (s *Server) linkFlowSession(r *http.Request, flowID, browserToken string) *authn.Session {
	if s.federationService != nil {
		if sid := s.federationService.LinkSessionID(r.Context(), flowID, browserToken); sid != "" {
			if session := s.browser(r).ForSessionID(sid); session != nil {
				return session
			}
		}
	}
	return authn.SessionFromContext(r.Context())
}

// projectFederationFlow is the flow's wire view with the application the
// sign-in continues to.
func (s *Server) projectFederationFlow(ctx context.Context, source *federation.FlowView) (*federationFlowView, error) {
	view, err := projectFederationFlow(source)
	if err != nil {
		return nil, err
	}
	view.Application = s.loginApplicationView(ctx, source.App)
	return view, nil
}

func projectFederationFlow(source *federation.FlowView) (*federationFlowView, error) {
	if source == nil {
		return nil, authn.ErrFederationStateInvalid()
	}
	view := &federationFlowView{
		Intent: string(source.Intent), ExpiresAt: source.ExpiresAt,
	}
	view.Provider.Slug = source.ProviderSlug
	view.Provider.DisplayName = source.ProviderDisplayName
	view.Provider.Protocol = source.Protocol
	switch source.Action.Kind {
	case federation.ActionCollectIdentity:
		view.Step = "identify"
	case federation.ActionPublishProof:
		view.Step = "proof"
		var ok bool
		if view.ProfileURL, ok = source.Action.Public["profileUrl"].(string); !ok || view.ProfileURL == "" {
			return nil, authn.ErrFederationStateInvalid()
		}
		if view.ProofURL, ok = source.Action.Public["proofUrl"].(string); !ok || view.ProofURL == "" {
			return nil, authn.ErrFederationStateInvalid()
		}
		if required, exists := source.Action.Public["requiresLocalUsername"]; exists {
			if view.RequiresLocalUsername, ok = required.(bool); !ok {
				return nil, authn.ErrFederationStateInvalid()
			}
		}
	default:
		return nil, authn.ErrFederationActionInvalid()
	}
	return view, nil
}

func federationBeginDestination(begin *federation.BeginResult) (string, error) {
	if begin == nil {
		return "", authn.ErrFederationStateInvalid()
	}
	switch begin.Action.Kind {
	case federation.ActionRedirect:
		if begin.Action.URL == "" {
			return "", authn.ErrFederationStateInvalid()
		}
		return begin.Action.URL, nil
	case federation.ActionCollectIdentity:
		return "/federation/flow/" + url.PathEscape(begin.FlowID), nil
	default:
		return "", authn.ErrFederationActionInvalid()
	}
}

func withFederationFlowBodyControls(handler http.HandlerFunc) http.HandlerFunc {
	controlled := withAdminBodyControls(handler)
	return func(w http.ResponseWriter, r *http.Request) {
		setFederationFlowHeaders(w)
		controlled(w, r)
	}
}

func setFederationFlowHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}
