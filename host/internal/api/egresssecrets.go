package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// maxSecretsBody bounds a set of secrets: every secret the Machines of a host bind, each sealed
// value and client secret of at most egressapi.MaxValue bytes, as maxRoutesBody bounds a routing
// table.
const maxSecretsBody = 64 << 20

// putGatewaySecrets takes the secrets orch's leader gives the host's egress gateway, whole, and
// answers 204. A host that runs no gateway is 501, and one in single-host mode, whose own Machine
// API gives its gateway the secrets, is 409. A secret with no sealed value, or one the gateway
// would refuse, is 422, and a set of a lower revision than one taken is 409 CodeStaleSecrets.
// The body holds sealed values, which the host passes on and cannot open (naru ADR 0104 item 7): no
// answer and no log line repeats them, nor the decoder's words about them.
func (s *Server) putGatewaySecrets(w http.ResponseWriter, r *http.Request) {
	eg := s.deps.Egress
	if eg == nil {
		writeJSON(w, http.StatusNotImplemented, hostapi.ErrorBody{Error: "this host was started with no --machine-gateway, so it has no egress gateway"})
		return
	}
	if s.deps.SingleHost {
		writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Error: "this host serves the Machine API itself in single-host mode, which gives its egress gateway the secrets"})
		return
	}
	var req hostapi.GatewaySecrets
	dec := json.NewDecoder(io.LimitReader(r.Body, maxSecretsBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeJSON(w, http.StatusBadRequest, hostapi.ErrorBody{Error: "the body is not one JSON object of the fields the API names"})
		return
	}
	for i, sc := range req.Secrets {
		if sc.Sealed == "" {
			invalid(w, fmt.Sprintf("secrets[%d]: the secret has no sealed value", i))
			return
		}
	}
	set := egressSecrets(req.Secrets)
	if _, err := (egressapi.Table{Listen: eg.Listen(), Secrets: set}).Check(); err != nil {
		invalid(w, err.Error())
		return
	}
	s.secretsMu.Lock()
	defer s.secretsMu.Unlock()
	if req.Revision < s.secretsTaken {
		writeJSON(w, http.StatusConflict, hostapi.ErrorBody{Code: hostapi.CodeStaleSecrets,
			Error: fmt.Sprintf("the set's revision %d is below %d, which this host took", req.Revision, s.secretsTaken)})
		return
	}
	if err := eg.SetSecrets(r.Context(), set); err != nil {
		s.deps.Log.Error("the egress gateway did not take the secrets", "revision", req.Revision, "err", err.Error())
		writeJSON(w, http.StatusServiceUnavailable, hostapi.ErrorBody{Error: "the host's egress gateway did not take the secrets"})
		return
	}
	s.secretsTaken = req.Revision
	w.WriteHeader(http.StatusNoContent)
}

// egressSecrets are the secrets as the gateway takes them, every field carried, the sealed value
// as it came.
func egressSecrets(in []hostapi.GatewaySecret) []egressapi.Secret {
	out := make([]egressapi.Secret, 0, len(in))
	for _, sc := range in {
		e := egressapi.Secret{
			SecretRef: egressapi.SecretRef{Caller: sc.Caller, Name: sc.Name},
			Hosts:     slices.Clone(sc.Hosts), Sealed: string(sc.Sealed), KeyID: sc.KeyID,
			Body: sc.Body, Query: sc.Query, Provider: sc.Provider,
		}
		if a := sc.GitHubApp; a != nil {
			e.GitHubApp = &egressapi.GitHubApp{AppID: a.AppID, InstallationID: a.InstallationID, API: a.API}
		}
		if o := sc.OAuthRefresh; o != nil {
			e.OAuth = &egressapi.OAuthRefresh{
				TokenURL: o.TokenURL, ClientID: o.ClientID, ClientAuth: o.ClientAuth,
				SealedClientSecret: string(o.SealedClientSecret), Scope: o.Scope,
			}
		}
		if l := sc.LLM; l != nil {
			e.LLM = &egressapi.LLM{Provider: l.Provider, AllowedModels: slices.Clone(l.AllowedModels),
				Limits: egressapi.LLMLimits{RequestsPerMinute: l.RequestsPerMinute, TokensPerDay: l.TokensPerDay}}
		}
		out = append(out, e)
	}
	return out
}
