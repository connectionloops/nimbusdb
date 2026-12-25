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
	// ErrorCodeBadRequest means a header or name is missing or invalid, or the
	// object store does not accept the name (400).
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
	// ErrorCodeNotImplemented is the answer to collection operations (501).
	ErrorCodeNotImplemented = 501
	// ErrorCodeUnavailable means busy, too late or storage unreachable; retry with backoff (503).
	ErrorCodeUnavailable = 503
)

const (
	// StatusHeader is the reply header that carries the status code.
	// It lets a client tell a failure from object data without looking at the body.
	StatusHeader = "nimbusStatus"

	// maxFileNameLength is the longest object name in bytes that S3 accepts.
	maxFileNameLength = 1024

	// maxPartitionKeyLength is the longest partition key in bytes.
	maxPartitionKeyLength = 1024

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
	errMissingFile      = errors.New("missing 'fileName' header")
	errFileBlank        = errors.New("invalid 'fileName' header: consists of white space only")
	errFileTooLong      = errors.New("invalid 'fileName' header: longer than 1024 bytes")
	errFileNotUTF8      = errors.New("invalid 'fileName' header: not valid UTF-8")
	errFileCharacters   = errors.New("invalid 'fileName' header: contains a control character or a backslash")
	errFileSegments     = errors.New("invalid 'fileName' header: contains an empty, '.' or '..' path segment")
	errInvalidOverwrite = errors.New("invalid 'overwrite' header: must be true or false")
	errMissingKey       = errors.New("missing 'partitionKey' header")
	errKeyTooLong       = errors.New("invalid 'partitionKey' header: longer than 1024 bytes")
	errKeyNotUTF8       = errors.New("invalid 'partitionKey' header: not valid UTF-8")
	errKeyCharacters    = errors.New("invalid 'partitionKey' header: contains a control character")
	errWrongShard       = errors.New("wrong shard for this 'partitionKey' header: " +
		"the shard id is XXH64(partitionKey) modulo the shard count, calculated with unsigned numbers")
)

// response is the outcome of one request, ready to be sent.
type response struct {
	// status is the status code for the nimbusStatus header.
	status int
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
		ErrorCodeInternalServerError, ErrorCodeNotImplemented, ErrorCodeUnavailable,
	}
	headers := make(map[int]nats.Header, len(statuses))
	for _, status := range statuses {
		headers[status] = nats.Header{StatusHeader: []string{strconv.Itoa(status)}}
	}
	return headers
}

// ExtractShardOperationHeaders extracts and validates the headers of a shard operation request.
// Names are validated here, once, and the returned names are the ones to use from then on.
// For collection operations only the type is extracted, because they are not implemented
// and their other headers have no defined meaning yet.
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
	if len(opStr) != 1 || opStr[0] < '0'+PointWrite || opStr[0] > '0'+CollectionRead {
		return headers, errInvalidType
	}
	op := int(opStr[0] - '0')
	headers.OperationType = op
	if op == CollectionWrite || op == CollectionRead {
		return headers, nil
	}

	// --- bucketName ---
	bn := h.Get("bucketName")
	if bn == "" {
		return headers, errMissingBucket
	}
	if s3utils.CheckValidBucketNameStrict(bn) != nil {
		return headers, errInvalidBucket
	}
	headers.BucketName = bn

	// --- fileName ---
	var err error
	headers.FileName, err = normaliseFileName(h.Get("fileName"))
	if err != nil {
		return headers, err
	}

	// --- overwrite (default true, writes only) ---
	// Exactly "true" or "false", for the same reason as the exact type values
	owStr := h.Get("overwrite")
	if op == PointWrite && owStr != "" {
		if owStr != "true" && owStr != "false" {
			return headers, errInvalidOverwrite
		}
		headers.Overwrite = owStr == "true"
	}

	// --- partitionKey ---
	headers.PartitionKey = h.Get("partitionKey")
	return headers, validatePartitionKey(headers.PartitionKey)
}

// validatePartitionKey checks the form of a partition key: 1 to 1024 bytes of valid
// UTF-8 without control characters. Whether the key belongs to the shard the request
// was sent to is checked by the callback, which knows its shard.
//
// params:
//   - key: The value of the partitionKey header
//
// return:
//   - error: The reason the key is not accepted
func validatePartitionKey(key string) error {
	if key == "" {
		return errMissingKey
	}
	if len(key) > maxPartitionKeyLength {
		return errKeyTooLong
	}
	if !utf8.ValidString(key) {
		return errKeyNotUTF8
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return errKeyCharacters
		}
	}
	return nil
}

// normaliseFileName validates an object name and returns the form used for storage.
// One leading slash is removed, because the object store treats "/a" and "a" as the
// same object and NimbusDb must agree with it when it orders requests per object.
// Names the object store would reject or silently change are refused here:
// empty names, names of white space only, invalid UTF-8, more than 1024 bytes, control
// characters, backslashes and empty, "." or ".." path segments (so also "a//b" and a
// trailing slash).
//
// params:
//   - name: The value of the fileName header
//
// return:
//   - string: The normalised name
//   - error: The reason the name is not accepted
func normaliseFileName(name string) (string, error) {
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		return "", errMissingFile
	}
	// The storage client takes a name of white space only for an empty one
	if strings.TrimSpace(name) == "" {
		return "", errFileBlank
	}
	if len(name) > maxFileNameLength {
		return "", errFileTooLong
	}
	if !utf8.ValidString(name) {
		return "", errFileNotUTF8
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '\\' {
			return "", errFileCharacters
		}
	}
	for rest, more := name, true; more; {
		var segment string
		segment, rest, more = strings.Cut(rest, "/")
		if segment == "" || segment == "." || segment == ".." {
			return "", errFileSegments
		}
	}
	return name, nil
}
