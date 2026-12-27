package db

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/minio/minio-go/v7/pkg/s3utils"
	"github.com/nats-io/nats.go"
)

// Status codes sent in the nimbusStatus header and in the JSON body of replies.
// See devdocs/api.md for what a client should do with each of them.
const (
	// SuccessCode means the request was carried out (200).
	SuccessCode = 200
	// ErrorCodeBadRequest means a header is missing or invalid, or the object
	// store does not accept the key (400).
	ErrorCodeBadRequest = 400
	// ErrorCodeForbidden means the storage key may not use this bucket or object (403).
	ErrorCodeForbidden = 403
	// ErrorCodeNotFound means the object or the bucket does not exist (404).
	ErrorCodeNotFound = 404
	// ErrorCodeConflict means overwrite=false and the object exists (409).
	ErrorCodeConflict = 409
	// ErrorCodeTooLarge means the object does not fit into one NATS reply (413).
	ErrorCodeTooLarge = 413
	// ErrorCodeInternalServerError means an unexpected failure or a recovered panic (500).
	ErrorCodeInternalServerError = 500
	// ErrorCodeUnavailable means busy, too late or storage unreachable; retry with backoff (503).
	ErrorCodeUnavailable = 503
)

const (
	// StatusHeader is the reply header that carries the status code.
	// It lets a client tell a failure from object data without looking at the body.
	StatusHeader = "nimbusStatus"

	// maxKeyLength is the longest partition key in bytes. S3 accepts paths of 1024
	// bytes, and NimbusDb appends a segment of its own to the key, see layout.go.
	maxKeyLength = 1000

	// unknownOperationType marks a request whose type header is missing or not known.
	unknownOperationType = -1
)

// The reasons a request is refused as invalid. Their texts go to the client.
// They are fixed texts on purpose: echoing header values back would let a
// client put arbitrary bytes into replies and logs.
var (
	errMissingType      = errors.New("missing 'type' header")
	errInvalidType      = errors.New("invalid 'type' header: must be 0, 1, 2 or 3")
	errMissingBucket    = errors.New("missing 'bucketName' header")
	errInvalidBucket    = errors.New("invalid 'bucketName' header: not a valid S3 bucket name")
	errMissingKey       = errors.New("missing 'partitionKey' header")
	errKeyBlank         = errors.New("invalid 'partitionKey' header: consists of white space only")
	errKeyTooLong       = errors.New("invalid 'partitionKey' header: longer than 1000 bytes")
	errKeyNotUTF8       = errors.New("invalid 'partitionKey' header: not valid UTF-8")
	errKeyCharacters    = errors.New("invalid 'partitionKey' header: contains a control character or a backslash")
	errKeySegments      = errors.New("invalid 'partitionKey' header: contains an empty, '.' or '..' path segment")
	errKeyReserved      = errors.New("invalid 'partitionKey' header: 'manifest.json' and digits followed by '.bin' are reserved path segments")
	errInvalidFrom      = errors.New("invalid 'from' header: must be a position from 1, in plain digits without sign or leading zero")
	errInvalidLimit     = errors.New("invalid 'limit' header: must be a number from 1 to 1000, in plain digits without sign or leading zero")
	errInvalidOverwrite = errors.New("invalid 'overwrite' header: must be true or false")
	errWrongShard       = errors.New("wrong shard for this 'partitionKey' header: the shard id is XXH64 of the key, " +
		"without its leading slash, modulo the shard count, calculated with unsigned numbers")
)

// response is the outcome of one request, ready to be sent.
type response struct {
	// status is the status code for the nimbusStatus header.
	status int
	// position is the place a successful line write gave its object, 0 for everything else.
	position int64
	// handedOver is true when a worker has passed the request on to a line reader.
	// There is nothing to send then: the line reader answers.
	handedOver bool
	// body is the reply body: object data for a successful read, JSON otherwise.
	body []byte
}

// failure builds the response for a request that was not carried out.
//
// params:
//   - status: The status code, one of the ErrorCode constants
//   - description: The text for the client. It must not contain internal details
//     such as library errors, host names or URLs; those belong in the log.
//
// return:
//   - response: The response with the JSON body {"error":description,"status":status}
func failure(status int, description string) response {
	return response{status: status, body: jsonBody(StatusResponse{Error: description, Status: status})}
}

// jsonBody encodes a reply body. The reply types contain only strings and
// integers, so encoding them cannot fail.
func jsonBody(value any) []byte {
	b, _ := json.Marshal(value)
	return b
}

// newStatusHeaders builds the reply headers for every status code once.
// Replies share these maps instead of allocating one per reply; nats.go only reads them.
func newStatusHeaders() map[int]nats.Header {
	statuses := []int{
		SuccessCode, ErrorCodeBadRequest, ErrorCodeForbidden, ErrorCodeNotFound, ErrorCodeConflict, ErrorCodeTooLarge,
		ErrorCodeInternalServerError, ErrorCodeUnavailable,
	}
	headers := make(map[int]nats.Header, len(statuses))
	for _, status := range statuses {
		headers[status] = nats.Header{StatusHeader: []string{strconv.Itoa(status)}}
	}
	return headers
}

// ExtractShardOperationHeaders extracts and validates the headers of a shard operation request.
// Bucket name and key are validated here, once, and the returned values are the ones to use
// from then on.
// Header names are case-sensitive.
//
// params:
//   - msg: The NATS message containing the operation request
//
// return:
//   - ShardOperationHeaders: The extracted headers. On error only OperationType is meaningful.
//   - error: An error if a required header is missing or invalid. Its text is safe to send to the client.
func ExtractShardOperationHeaders(msg *nats.Msg) (ShardOperationHeaders, error) {
	h := msg.Header
	headers := ShardOperationHeaders{OperationType: unknownOperationType, Overwrite: true}

	// --- type ---
	opStr := h.Get("type")
	if opStr == "" {
		return headers, errMissingType
	}
	// Exactly one digit: other spellings of the same number, such as "+1" or "01",
	// are refused, so that every implementation of the API accepts the same values
	if len(opStr) != 1 || opStr[0] < '0'+PointWrite || opStr[0] > '0'+LineRead {
		return headers, errInvalidType
	}
	op := int(opStr[0] - '0')
	headers.OperationType = op

	// --- bucketName ---
	bn := h.Get("bucketName")
	if bn == "" {
		return headers, errMissingBucket
	}
	if s3utils.CheckValidBucketNameStrict(bn) != nil {
		return headers, errInvalidBucket
	}
	headers.BucketName = bn

	// --- partitionKey ---
	var err error
	headers.PartitionKey, err = normaliseKey(h.Get("partitionKey"))
	if err != nil {
		return headers, err
	}

	// --- overwrite (default true, point writes only; ignored by every other operation) ---
	// Exactly "true" or "false", for the same reason as the exact type values
	owStr := h.Get("overwrite")
	if op == PointWrite && owStr != "" {
		if owStr != "true" && owStr != "false" {
			return headers, errInvalidOverwrite
		}
		headers.Overwrite = owStr == "true"
	}

	// --- from and limit (line reads only; ignored by every other operation) ---
	if op == LineRead {
		from, ok := parsePosition(h.Get("from"), 1)
		if !ok {
			return headers, errInvalidFrom
		}
		limit, ok := parsePosition(h.Get("limit"), DefaultLineReadLimit)
		if !ok || limit > DefaultLineReadLimit {
			return headers, errInvalidLimit
		}
		headers.From, headers.Limit = from, int(limit)
	}

	return headers, nil
}

// parsePosition reads a header that holds a whole number from 1.
// Only plain decimal digits are accepted: no sign, no leading zero, no spaces. Like
// for the type header, every implementation of the API then accepts the same values.
//
// params:
//   - text: The value of the header
//   - missing: The number to return for an empty value, which means the header is not set
//
// return:
//   - int64: The number, at least 1
//   - bool: False if the value is not such a number or too large to hold
func parsePosition(text string, missing int64) (int64, bool) {
	if text == "" {
		return missing, true
	}
	if text[0] < '1' || text[0] > '9' {
		return 0, false
	}
	number, err := strconv.ParseInt(text, 10, 64)
	return number, err == nil
}

// normaliseKey validates a partition key and returns the form used for storage.
// One leading slash is removed, because the object store treats "/a" and "a" as the
// same object and NimbusDb must agree with it when it orders requests per object.
// Keys the object store would reject or silently change are refused here:
// empty keys, keys of white space only, invalid UTF-8, more than 1000 bytes, control
// characters, backslashes and empty, "." or ".." path segments (so also "a//b" and a
// trailing slash). Segments that are names of NimbusDb's own files are refused as well.
//
// params:
//   - key: The value of the partitionKey header
//
// return:
//   - string: The normalised key
//   - error: The reason the key is not accepted
func normaliseKey(key string) (string, error) {
	key = strings.TrimPrefix(key, "/")
	if key == "" {
		return "", errMissingKey
	}
	// The storage client takes a name of white space only for an empty one
	if strings.TrimSpace(key) == "" {
		return "", errKeyBlank
	}
	if len(key) > maxKeyLength {
		return "", errKeyTooLong
	}
	if !utf8.ValidString(key) {
		return "", errKeyNotUTF8
	}
	for _, r := range key {
		if unicode.IsControl(r) || r == '\\' {
			return "", errKeyCharacters
		}
	}
	for rest, more := key, true; more; {
		var segment string
		segment, rest, more = strings.Cut(rest, "/")
		if segment == "" || segment == "." || segment == ".." {
			return "", errKeySegments
		}
		if isReservedSegment(segment) {
			return "", errKeyReserved
		}
	}
	return key, nil
}

// isReservedSegment reports whether a path segment is the name of one of the files
// NimbusDb keeps under every key (see layout.go): "manifest.json", or one or more
// ASCII digits followed by ".bin". The comparison is exact and case-sensitive.
// With such a segment inside a key, the file of one key would also be a folder of
// another one, for example "a/0.bin" and "a/0.bin/0.bin". The object store keeps both,
// but its recursive listing shows only the first, so backups would miss files silently.
func isReservedSegment(segment string) bool {
	if segment == "manifest.json" {
		return true
	}
	digits, isBin := strings.CutSuffix(segment, ".bin")
	if !isBin || digits == "" {
		return false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}
