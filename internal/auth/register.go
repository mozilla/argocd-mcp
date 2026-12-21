package auth

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"
)

type registerRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	Scope                   string   `json:"scope"`
}

// HandleRegister serves POST /register.
func HandleRegister(opts AuthorizeOptions, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req registerRequest
		clientID := opts.ClientID
		dec := json.NewDecoder(r.Body)
		err := dec.Decode(&req)
		if len(opts.DexClients) > 0 {
			if err != nil || dec.Decode(new(any)) != io.EOF || len(req.RedirectURIs) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
				return
			}
			clientID = opts.DexClients[req.RedirectURIs[0]]
			for _, uri := range req.RedirectURIs {
				if clientID == "" || opts.DexClients[uri] != clientID {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
					return
				}
			}
		} else if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			logger.Debug("register: could not decode request body", slog.String("error", err.Error()))
		}

		resp := map[string]any{
			"client_id":                  clientID,
			"client_id_issued_at":        time.Now().Unix(),
			"token_endpoint_auth_method": "none",
		}

		if len(req.RedirectURIs) > 0 {
			resp["redirect_uris"] = req.RedirectURIs
		}
		if req.ClientName != "" {
			resp["client_name"] = req.ClientName
		}
		if len(req.GrantTypes) > 0 {
			resp["grant_types"] = req.GrantTypes
		}
		if len(req.ResponseTypes) > 0 {
			resp["response_types"] = req.ResponseTypes
		}
		if req.Scope != "" {
			resp["scope"] = req.Scope
		}

		writeJSON(w, http.StatusCreated, resp)
	}
}
