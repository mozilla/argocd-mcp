package auth

import (
	"net/url"
	"slices"
	"strings"
)

// DexClients binds registered redirect URIs to public Dex client IDs.
type DexClients map[string]string

func (clients DexClients) matches(v url.Values) bool {
	return len(v["client_id"]) == 1 && len(v["redirect_uri"]) == 1 &&
		v.Get("client_id") != "" && clients[v.Get("redirect_uri")] == v.Get("client_id")
}

func (clients DexClients) validGrant(v url.Values) bool {
	if len(v["grant_type"]) != 1 || len(v["client_id"]) != 1 {
		return false
	}
	switch v.Get("grant_type") {
	case "authorization_code":
		return clients.matches(v)
	case "refresh_token":
		// Refresh requests normally omit redirect_uri. Dex verifies token ownership.
		if v.Has("redirect_uri") {
			return clients.matches(v)
		}
		for _, id := range clients {
			if id == v.Get("client_id") {
				return true
			}
		}
	}
	return false
}

func dexAudienceScope(scopes, clientID, audience string) string {
	scope := "audience:server:client_id:" + audience
	if clientID == audience || slices.Contains(strings.Fields(scopes), scope) {
		return scopes
	}
	return scopes + " " + scope
}
