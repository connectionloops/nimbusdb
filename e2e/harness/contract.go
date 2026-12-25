package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nats-io/nats.go"
)

// Status codes of the wire contract, as carried in the nimbusStatus header.
const (
	OK            = 200
	BadRequest    = 400
	Forbidden     = 403
	NotFound      = 404
	Conflict      = 409
	TooLarge      = 413
	InternalError = 500
	Busy          = 503
)

// Values of the type request header.
const (
	TypeWrite     = "0"
	TypeRead      = "1"
	TypeLineWrite = "2"
	TypeLineRead  = "3"
)

// StatusHeader is the reply header that tells an error from data.
const StatusHeader = "nimbusStatus"

// replyHeaderSize is the length of NATS/1.0\r\nnimbusStatus: 200\r\n\r\n. The largest readable object depends on it.
const replyHeaderSize = 31

// leakedInternals matches what no sentence for humans contains: URLs, addresses, stack frames, memory addresses, the
// names of the containers and the credentials of a lab, and the names of test buckets, which a text must not repeat.
// Error texts are free otherwise, so ordinary words such as "timeout" are no reason to fail. Tests that want to know
// whether a certain text leaks plant a marker in it.
var leakedInternals = regexp.MustCompile(`(?i)://` +
	`|\b\d{1,3}(\.\d{1,3}){3}\b|\[[0-9a-f]*:[0-9a-f:]*\]|[a-z0-9.-]+:\d{4,5}\b` +
	`|goroutine \d|\.(go|rs|c|cc|cpp|cs|java|js|ts|py|zig):\d|\b0x[0-9a-f]{6,}` +
	`|` + regexp.QuoteMeta(testHost) + `|` + containerLabel + `|` + labAccessKey + `|` + bucketPrefix)

// knownStatus lists the codes a client has to be able to handle, exactly as the header spells them.
var knownStatus = map[string]int{
	"200": OK, "400": BadRequest, "403": Forbidden, "404": NotFound, "409": Conflict, "413": TooLarge,
	"500": InternalError, "503": Busy,
}

// ParseReply reads the status of a reply and checks the rules that hold for every reply whatever was asked: exactly one
// header, nimbusStatus with a known code, in a header block of 31 bytes, and, for failures, the documented JSON body
// without internals in its text.
//
// params:
//   - msg: The reply as it came from NATS.
//
// return:
//   - int: The status code, or 0 when there is none.
//   - error: The first rule the reply breaks, or nil.
func ParseReply(msg *nats.Msg) (int, error) {
	status, err := parseStatus(msg)
	if err != nil || status == OK {
		return status, err
	}
	return status, checkFailureBody(status, msg.Data)
}

// parseStatus reads the status of a message that has nimbusStatus and no other header.
func parseStatus(msg *nats.Msg) (int, error) {
	values := msg.Header[StatusHeader]
	if len(values) != 1 || len(msg.Header) != 1 {
		return 0, fmt.Errorf("the reply must have one header, %s, but has %v (body %s)", StatusHeader, msg.Header, Preview(msg.Data))
	}
	status, known := knownStatus[values[0]]
	if !known {
		return 0, fmt.Errorf("%s is %q, which is not a code of the contract", StatusHeader, values[0])
	}
	// The client library trims header values. The size it counted on the wire shows what it removed.
	if size := msg.Size() - len(msg.Subject) - len(msg.Reply) - len(msg.Data); size != replyHeaderSize {
		return status, fmt.Errorf("the header block of the %d reply has %d bytes, want %d", status, size, replyHeaderSize)
	}
	return status, nil
}

// checkFailureBody verifies the body of a reply that reports a failure.
func checkFailureBody(status int, body []byte) error {
	text, err := parseStatusBody(status, body)
	if err != nil {
		return err
	}
	return checkFailureText(status, text)
}

// checkFailureText verifies the sentence for humans.
func checkFailureText(status int, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("the %d reply has an empty error text", status)
	}
	if leak := leakedInternals.FindString(text); leak != "" {
		return fmt.Errorf("the %d reply leaks %q to the client: %q", status, leak, text)
	}
	return nil
}

// parseStatusBody checks that a body is exactly {"error":"...","status":code} and returns the error text.
func parseStatusBody(status int, body []byte) (string, error) {
	fields, err := parseObject(body, "error", "status")
	if err != nil {
		return "", fmt.Errorf("the body of the %d reply is not the documented JSON: %w (body %s)", status, err, Preview(body))
	}
	return parseOutcome(status, fields, body)
}

// parseOutcome checks the fields error and status, which every body except data has, and returns the error text.
func parseOutcome(status int, fields map[string]json.RawMessage, body []byte) (string, error) {
	if string(fields["status"]) != strconv.Itoa(status) {
		return "", fmt.Errorf("the header says %d but the body says %s", status, fields["status"])
	}
	// Decoding null into a string would succeed, so the quote is checked first.
	var text string
	if fields["error"][0] != '"' || json.Unmarshal(fields["error"], &text) != nil {
		return "", fmt.Errorf("the error of the %d reply is no text: %s", status, Preview(body))
	}
	return text, nil
}

// parseObject reads a JSON object that has exactly the given keys, each once and in this spelling, and nothing behind
// it. The order of the keys and white space are free. Decoding into a struct would accept other spellings and
// duplicates.
func parseObject(body []byte, keys ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(body) {
		return nil, errors.New("it is not UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, errors.New("it is not an object")
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		if _, twice := fields[key]; twice || !slices.Contains(keys, key) {
			return nil, fmt.Errorf("the key %q is unknown or repeated", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows the object")
	}
	if len(fields) != len(keys) {
		return nil, fmt.Errorf("it must have the keys %v", keys)
	}
	return fields, nil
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

// ParseLineWriteBody reads the body of a successful line write.
//
// params:
//   - body: The reply body.
//
// return:
//   - int: The position of the new object.
//   - error: Why the body is not {"error":"","status":200,"position":n}, or nil.
func ParseLineWriteBody(body []byte) (int, error) {
	fields, err := parseObject(body, "error", "status", "position")
	if err != nil {
		return 0, fmt.Errorf("the body of the line write is not the documented JSON: %w (body %s)", err, Preview(body))
	}
	text, err := parseOutcome(OK, fields, body)
	if err != nil {
		return 0, err
	}
	if text != "" {
		return 0, fmt.Errorf("a successful line write carries the error text %q", text)
	}
	return parsePosition(string(fields["position"]))
}

// parsePosition reads a position, which is a plain decimal number from 1 on.
func parsePosition(text string) (int, error) {
	position, err := strconv.Atoi(text)
	if err != nil || position < 1 || strconv.Itoa(position) != text {
		return 0, fmt.Errorf("%q is not a position", text)
	}
	return position, nil
}

// ParseShardCount reads the body of a getShardCount reply.
//
// params:
//   - body: The reply body.
//
// return:
//   - int: The number of shards.
//   - error: Why the body is not {"shardCount":N}, or nil.
func ParseShardCount(body []byte) (int, error) {
	fields, err := parseObject(body, "shardCount")
	if err != nil {
		return 0, fmt.Errorf(`%w, want {"shardCount":N}, got %s`, err, Preview(body))
	}
	count, err := strconv.Atoi(string(fields["shardCount"]))
	if err != nil || count < 1 {
		return 0, fmt.Errorf("the shard count is %s, want a positive whole number", fields["shardCount"])
	}
	return count, nil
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
