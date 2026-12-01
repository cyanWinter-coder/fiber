package idempotency

// response is a struct that represents the response of a request.
// generation tool `go install github.com/tinylib/msgp@latest`
//
// Idempotency payloads are stored in backing storage, so keep headers/bodies bounded.
//
//go:generate msgp -o=response_msgp.go -tests=true -unexported
type response struct {
	Headers map[string][]string `msg:"hs,limit=1024"` // HTTP header count norms are well below this.
	// Fingerprint is the RequestFingerprint of the request the entry answers,
	// empty when the middleware ran without one. A replay carrying another
	// non-empty fingerprint for the same key is a conflict, not a replay.
	Fingerprint string `msg:"fp"`
	Body        []byte `msg:"b"` // Idempotency bodies are bounded by storage policy, not msgp limits.
	StatusCode  int    `msg:"sc"`
}
