package connectors

import "github.com/Deivisan/OpenBot-Server/go/internal/teamapi"

// errUnsupported is the honest 400 for a route whose action has no
// producer on this host (mirrors the teamapi helpers; the dispatcher
// renders *teamapi.Error as the Rust error frame).
func errUnsupported(message string) *teamapi.Error {
	return &teamapi.Error{Code: "unsupported", Message: message, Status: 400}
}

// errHost is the honest 500 for a CentralAuth failure while the
// account is signed in: the upstream call failed, not the request.
func errHost(message string) *teamapi.Error {
	return &teamapi.Error{Code: "host_error", Message: message, Status: 500}
}

// errInvalid is the honest 400 for a malformed request body.
func errInvalid(message string) *teamapi.Error {
	return &teamapi.Error{Code: "invalid_request", Message: message, Status: 400}
}

// errNotFound is the honest 404 for an unknown id.
func errNotFound(message string) *teamapi.Error {
	return &teamapi.Error{Code: "not_found", Message: message, Status: 404}
}
