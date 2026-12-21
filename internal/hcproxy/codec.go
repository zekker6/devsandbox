// Package hcproxy provides a filtering proxy for the herdr-core (`hc`) socket.
//
// SECURITY MODEL: herdr-core runs programs on the host, reads any terminal's
// screen, types into any terminal and reads and writes host files, so the host
// socket is NOT bind-mounted into the sandbox; only this proxy's socket is.
// Every method without a validator is denied. The one workflow the proxy
// permits is starting a program the user listed in the host configuration in a
// new terminal and following that terminal to its end. A later request may
// only name a terminal that the host reports as running one of those programs
// as a child of the sandbox's own terminal.
//
// An allowed request is never forwarded as received. The proxy rebuilds it
// from the fields it validated, so a key the filter and herdr-core's parser
// would read differently cannot reach herdr-core at all.
package hcproxy

import (
	"encoding/json"
	"fmt"

	"devsandbox/internal/socketproxy"
)

// PayloadVersion is the herdr-core release whose `terminal.run` option set
// runParams enumerates. The hc CLI serializes that whole set on every call, so
// an option added by a newer release denies the request, naming itself, until
// it is vetted and added here.
const PayloadVersion = "0.1.23"

// herdr-core speaks JSON-RPC 2.0, one message per line. Verified against
// herdr-core 0.1.23 (protocol generation 1), e.g.
//
//	{"id":1,"jsonrpc":"2.0","method":"terminal.get","params":{"caller":"t1","terminal":"t1"}}\n
const jsonrpcVersion = "2.0"

// maxIDBytes bounds the correlation id the proxy echoes back.
const maxIDBytes = 64

// request is one client-to-server call. ID stays raw because JSON-RPC allows a
// number or a string and the proxy only ever echoes it.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// parseRequest decodes one request line.
//
// A request without an id is a JSON-RPC notification, which the server never
// answers. The proxy relays exactly one reply per forwarded request, so a
// notification is refused rather than left to stall the connection.
func parseRequest(raw []byte) (request, error) {
	var req request
	if err := socketproxy.StrictUnmarshal(raw, &req); err != nil {
		return request{}, fmt.Errorf("parse request: %w", err)
	}
	if req.JSONRPC != jsonrpcVersion {
		return request{}, fmt.Errorf("request is not JSON-RPC %s", jsonrpcVersion)
	}
	if !validID(req.ID) {
		// The id is not echoed: it is the part that failed validation.
		return request{}, fmt.Errorf("request id must be a number or a short string")
	}
	if req.Method == "" {
		return request{ID: req.ID}, fmt.Errorf("request has no method")
	}
	return req, nil
}

// validID reports whether raw is a JSON number or string short enough to echo.
func validID(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > maxIDBytes {
		return false
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil && n != "" {
		return true
	}
	var s string
	return raw[0] == '"' && json.Unmarshal(raw, &s) == nil
}

type errorData struct {
	Kind string `json:"kind"`
}

type errorBody struct {
	Code    int       `json:"code"`
	Message string    `json:"message"`
	Data    errorData `json:"data"`
}

type errorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   errorBody       `json:"error"`
}

// denyResponse builds the error line returned for a denied request, shaped
// like a herdr-core error so the hc CLI reports it instead of waiting.
func denyResponse(id json.RawMessage, reason string) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	body, err := json.Marshal(errorResponse{
		JSONRPC: jsonrpcVersion,
		ID:      id,
		Error:   errorBody{Code: -32000, Message: "hc-proxy: " + reason, Data: errorData{Kind: "forbidden"}},
	})
	if err != nil {
		// Cannot happen for these types, but never return a malformed line:
		// the client would block waiting for a parseable reply.
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"hc-proxy: denied","data":{"kind":"forbidden"}}}`)
	}
	return body
}

// forward builds the line sent upstream for an allowed request. params is
// always a struct this package declares, never the bytes the client sent.
func forward(id json.RawMessage, method string, params any) ([]byte, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode %s params: %w", method, err)
	}
	return json.Marshal(request{JSONRPC: jsonrpcVersion, ID: id, Method: method, Params: body})
}
