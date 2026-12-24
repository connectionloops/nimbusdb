package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go"
)

// Status codes of the wire contract, as carried in the nimbusStatus header.
const (
	OK             = 200
	BadRequest     = 400
	Forbidden      = 403
	NotFound       = 404
	Conflict       = 409
	TooLarge       = 413
	InternalError  = 500
	NotImplemented = 501
	Busy           = 503
)

// Values of the type request header.
const (
	TypeWrite           = "0"
	TypeRead            = "1"
	TypeCollectionWrite = "2"
	TypeCollectionRead  = "3"
)

// StatusHeader is the reply header that tells an error from data.
const StatusHeader = "nimbusStatus"

// leakedInternals matches text that belongs in the server log and must never reach a client: URLs, addresses, stack
// traces, and the messages of the storage service and of network libraries.
var leakedInternals = regexp.MustCompile(`(?i)://|\d+\.\d+\.\d+\.\d+|:\d{4,5}\b|goroutine|panic|\.(go|rs):\d+` +
	`|minio|nosuch|precondition|pre-condition|the specified (key|bucket)|unsupported characters` +
	`|\bdial\b|\blookup\b|no such host|connection re(fused|set)|broken pipe|i/o timeout|deadline exceeded|\bEOF\b`)

// knownStatus is the set of codes a client has to be able to handle.
var knownStatus = map[int]bool{
	OK: true, BadRequest: true, Forbidden: true, NotFound: true, Conflict: true, TooLarge: true,
	InternalError: true, NotImplemented: true, Busy: true,
}

// statusBody is the JSON body of failures and of successful writes. Pointers tell a missing field from a zero one.
type statusBody struct {
	Error  *string `json:"error"`
	Status *int    `json:"status"`
}

// ParseReply reads the status of a reply and checks the rules that hold for every reply whatever was asked: exactly one
// header, nimbusStatus with a known code, and, for failures, the documented JSON body without internals in its text.
//
// params:
//   - request: What was asked. An error text may repeat it.
//   - msg: The reply as it came from NATS.
//
// return:
//   - int: The status code, or 0 when there is none.
//   - error: The first rule the reply breaks, or nil.
func ParseReply(request, msg *nats.Msg) (int, error) {
	values := msg.Header[StatusHeader]
	if len(values) != 1 || len(msg.Header) != 1 {
		return 0, fmt.Errorf("the reply must have one header, %s, but has %v (body %s)", StatusHeader, msg.Header, Preview(msg.Data))
	}
	status, err := strconv.Atoi(values[0])
	if err != nil || !knownStatus[status] {
		return 0, fmt.Errorf("%s is %q, which is not a code of the contract", StatusHeader, values[0])
	}
	if status == OK {
		return status, nil
	}
	return status, checkFailureBody(request, status, msg.Data)
}

// checkFailureBody verifies the body of a reply that reports a failure.
func checkFailureBody(request *nats.Msg, status int, body []byte) error {
	text, err := parseStatusBody(status, body)
	if err != nil {
		return err
	}
	if text == "" {
		return fmt.Errorf("the %d reply has an empty error text", status)
	}
	if leak := leakedInternals.FindString(withoutEcho(request, text)); leak != "" {
		return fmt.Errorf("the %d reply leaks %q to the client: %q", status, leak, text)
	}
	return nil
}

// withoutEcho removes header values of the request from an error text. A server may repeat what the client sent, even if
// that happens to look like an address or a library message.
func withoutEcho(request *nats.Msg, text string) string {
	for _, values := range request.Header {
		for _, value := range values {
			// Harmless values stay: removing a short one such as "." could hide a real leak.
			if leakedInternals.MatchString(value) {
				text = strings.ReplaceAll(text, value, "")
			}
		}
	}
	return text
}

// parseStatusBody checks that a body is exactly {"error":...,"status":code} and returns the error text.
func parseStatusBody(status int, body []byte) (string, error) {
	var parsed statusBody
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		return "", fmt.Errorf("the body of the %d reply is not the documented JSON: %w (body %s)", status, err, Preview(body))
	}
	if decoder.More() || parsed.Error == nil || parsed.Status == nil {
		return "", fmt.Errorf("the body of the %d reply must hold just error and status, got %s", status, Preview(body))
	}
	if *parsed.Status != status {
		return "", fmt.Errorf("the header says %d but the body says %d", status, *parsed.Status)
	}
	return *parsed.Error, nil
}

// CheckWriteBody verifies the body of a successful write.
//
// params:
//   - body: The reply body.
//
// return:
//   - error: Why the body is not {"error":"","status":200}, or nil.
func CheckWriteBody(body []byte) error {
	text, err := parseStatusBody(OK, body)
	if err != nil {
		return err
	}
	if text != "" {
		return fmt.Errorf("a successful write carries the error text %q", text)
	}
	return nil
}

// Preview shortens a body so that it can be printed in a failure message.
//
// params:
//   - body: Any bytes.
//
// return:
//   - string: The quoted start of the body, with its length when it was cut.
func Preview(body []byte) string {
	const limit = 120
	if len(body) <= limit {
		return fmt.Sprintf("%q", body)
	}
	return fmt.Sprintf("%q... (%d bytes)", body[:limit], len(body))
}
