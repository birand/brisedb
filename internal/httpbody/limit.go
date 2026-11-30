package httpbody

import (
	"errors"
	"net/http"
)

// ErrUploadTooLarge represents an upload rejected by another HTTP server.
var ErrUploadTooLarge = errors.New("upload exceeds size limit")

// LimitUpload rejects oversized declared bodies and caps reads of other
// bodies. A zero limit leaves the request body unchanged.
func LimitUpload(w http.ResponseWriter, r *http.Request, maxBytes int64) bool {
	if maxBytes <= 0 {
		return true
	}
	if r.ContentLength > maxBytes {
		http.Error(w, ErrUploadTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	return true
}

// RejectOversize sends 413 for a limit enforced locally or downstream.
func RejectOversize(w http.ResponseWriter, err error) bool {
	var limitErr *http.MaxBytesError
	if errors.As(err, &limitErr) || errors.Is(err, ErrUploadTooLarge) {
		http.Error(w, ErrUploadTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return true
	}
	return false
}
