package main

import (
	"encoding/json"
	"net/http"
)

const apiPrefix = "/api/v1"

type clientIdentity struct {
	ClientVersion   string `json:"client_version"`
	CompatibilityID string `json:"compatibility_id"`
}

type apiErrorResponse struct {
	Error                   string `json:"error"`
	ExpectedCompatibilityID string `json:"expected_compatibility_id,omitempty"`
}

func writeAPIError(w http.ResponseWriter, status int, code string, expectedCompatibilityID string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiErrorResponse{
		Error:                   code,
		ExpectedCompatibilityID: expectedCompatibilityID,
	})
}

// validateClientIdentity answers a client this service cannot admit. It returns
// the status and code it sent, or a zero status for an admitted client.
func validateClientIdentity(w http.ResponseWriter, config Config, identity clientIdentity) (int, string) {
	if !validateVersion(identity.ClientVersion) {
		const status, code = http.StatusBadRequest, "invalid_client_version"
		writeAPIError(w, status, code, "")
		return status, code
	}
	if identity.CompatibilityID != config.Service.CompatibilityID {
		const status, code = http.StatusUpgradeRequired, "incompatible_client"
		writeAPIError(w, status, code, config.Service.CompatibilityID)
		return status, code
	}
	return 0, ""
}
