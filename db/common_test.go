package db

import (
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
)

func TestExtractShardOperationHeaders_Valid(t *testing.T) {
	tests := []struct {
		name    string
		headers []string
		want    ShardOperationHeaders
	}{
		{"write", []string{"type", "0", "bucketName", "my-bucket", "partitionKey", "dir/file"},
			ShardOperationHeaders{PointWrite, "dir/file", "my-bucket", true, 0, 0}},
		{"write with leading slash", []string{"type", "0", "bucketName", "my-bucket", "partitionKey", "/dir/file"},
			ShardOperationHeaders{PointWrite, "dir/file", "my-bucket", true, 0, 0}},
		{"write overwrite true", []string{"type", "0", "bucketName", "my-bucket", "partitionKey", "f", "overwrite", "true"},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", true, 0, 0}},
		{"write overwrite false", []string{"type", "0", "bucketName", "my-bucket", "partitionKey", "f", "overwrite", "false"},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", false, 0, 0}},
		{"read", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", "f"},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, 0, 0}},
		{"read ignores overwrite", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", "f", "overwrite", "nonsense"},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, 0, 0}},
		{"line write", []string{"type", "2", "bucketName", "my-bucket", "partitionKey", "/visits/42"},
			ShardOperationHeaders{LineWrite, "visits/42", "my-bucket", true, 0, 0}},
		{"line write ignores overwrite", []string{"type", "2", "bucketName", "my-bucket", "partitionKey", "f", "overwrite", "maybe"},
			ShardOperationHeaders{LineWrite, "f", "my-bucket", true, 0, 0}},
		{"line read", []string{"type", "3", "bucketName", "my-bucket", "partitionKey", "f"},
			ShardOperationHeaders{LineRead, "f", "my-bucket", true, 1, 1000}},
		{"unknown header is ignored", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", "f", "fileName", "other"},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, 0, 0}},
		{"unicode key", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", "dir/日本語 file.txt"},
			ShardOperationHeaders{PointRead, "dir/日本語 file.txt", "my-bucket", true, 0, 0}},
		{"dots inside segments", []string{"type", "1", "bucketName", "my.bucket", "partitionKey", "a.b/..c/d../.e"},
			ShardOperationHeaders{PointRead, "a.b/..c/d../.e", "my.bucket", true, 0, 0}},
		{"white space around a key", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", " a "},
			ShardOperationHeaders{PointRead, " a ", "my-bucket", true, 0, 0}},
		{"longest key", []string{"type", "1", "bucketName", "my-bucket", "partitionKey", "/" + strings.Repeat("a", 1000)},
			ShardOperationHeaders{PointRead, strings.Repeat("a", 1000), "my-bucket", true, 0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExtractShardOperationHeaders(shardRequest("", tt.headers...))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("headers = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestExtractShardOperationHeaders_Invalid(t *testing.T) {
	valid := func(name, value string) []string {
		headers := map[string]string{"type": "0", "bucketName": "my-bucket", "partitionKey": "file"}
		headers[name] = value
		var list []string
		for key, value := range headers {
			if value != "" {
				list = append(list, key, value)
			}
		}
		return list
	}
	tests := []struct {
		name     string
		headers  []string
		wantErr  error
		wantType int
	}{
		{"no headers", nil, errMissingType, unknownOperationType},
		{"no type", valid("type", ""), errMissingType, unknownOperationType},
		{"type is a word", valid("type", "write"), errInvalidType, unknownOperationType},
		{"type too high", valid("type", "4"), errInvalidType, unknownOperationType},
		{"type negative", valid("type", "-1"), errInvalidType, unknownOperationType},
		{"type with a sign", valid("type", "+1"), errInvalidType, unknownOperationType},
		{"type with a leading zero", valid("type", "01"), errInvalidType, unknownOperationType},
		{"type with a space", valid("type", "1 "), errInvalidType, unknownOperationType},
		{"type with a fraction", valid("type", "1.0"), errInvalidType, unknownOperationType},
		{"type as another digit character", valid("type", "\u0661"), errInvalidType, unknownOperationType},
		{"type header in other case", []string{"Type", "0", "bucketName", "my-bucket", "partitionKey", "file"}, errMissingType, unknownOperationType},
		{"no bucket", valid("bucketName", ""), errMissingBucket, PointWrite},
		{"bucket too short", valid("bucketName", "ab"), errInvalidBucket, PointWrite},
		{"bucket upper case", valid("bucketName", "My-Bucket"), errInvalidBucket, PointWrite},
		{"bucket with slash", valid("bucketName", "bucket/other"), errInvalidBucket, PointWrite},
		{"bucket with underscore", valid("bucketName", "my_bucket"), errInvalidBucket, PointWrite},
		{"bucket like an IP address", valid("bucketName", "192.168.1.1"), errInvalidBucket, PointWrite},
		{"no key", valid("partitionKey", ""), errMissingKey, PointWrite},
		{"key in a header with another name", []string{"type", "0", "bucketName", "my-bucket", "fileName", "file"}, errMissingKey, PointWrite},
		{"key is only a slash", valid("partitionKey", "/"), errMissingKey, PointWrite},
		{"key is a space", valid("partitionKey", " "), errKeyBlank, PointWrite},
		{"key is a slash and a space", valid("partitionKey", "/ "), errKeyBlank, PointWrite},
		{"key is a no-break space", valid("partitionKey", "\u00a0"), errKeyBlank, PointWrite},
		{"key is Unicode white space", valid("partitionKey", "\u2003\u3000 \u2028"), errKeyBlank, PointWrite},
		{"key too long", valid("partitionKey", strings.Repeat("a", 1001)), errKeyTooLong, PointWrite},
		{"key not UTF-8", valid("partitionKey", "a\xffb"), errKeyNotUTF8, PointWrite},
		{"key with newline", valid("partitionKey", "a\nb"), errKeyCharacters, PointWrite},
		{"key with NUL", valid("partitionKey", "a\x00b"), errKeyCharacters, PointWrite},
		{"key with DEL", valid("partitionKey", "a\x7fb"), errKeyCharacters, PointWrite},
		{"key with C1 control", valid("partitionKey", "a\u0085b"), errKeyCharacters, PointWrite},
		{"key with backslash", valid("partitionKey", `a\b`), errKeyCharacters, PointWrite},
		{"key with two leading slashes", valid("partitionKey", "//a"), errKeySegments, PointWrite},
		{"key with empty segment", valid("partitionKey", "a//b"), errKeySegments, PointWrite},
		{"key with trailing slash", valid("partitionKey", "a/"), errKeySegments, PointWrite},
		{"key is dot", valid("partitionKey", "."), errKeySegments, PointWrite},
		{"key with dot segment", valid("partitionKey", "a/./b"), errKeySegments, PointWrite},
		{"key with dot-dot segment", valid("partitionKey", "a/../b"), errKeySegments, PointWrite},
		{"key ends with dot-dot", valid("partitionKey", "/a/.."), errKeySegments, PointWrite},
		{"overwrite is a word", valid("overwrite", "maybe"), errInvalidOverwrite, PointWrite},
		{"overwrite is 1", valid("overwrite", "1"), errInvalidOverwrite, PointWrite},
		{"overwrite is 0", valid("overwrite", "0"), errInvalidOverwrite, PointWrite},
		{"overwrite is T", valid("overwrite", "T"), errInvalidOverwrite, PointWrite},
		{"overwrite is f", valid("overwrite", "f"), errInvalidOverwrite, PointWrite},
		{"overwrite is True", valid("overwrite", "True"), errInvalidOverwrite, PointWrite},
		{"overwrite is FALSE", valid("overwrite", "FALSE"), errInvalidOverwrite, PointWrite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExtractShardOperationHeaders(shardRequest("", tt.headers...))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if got.OperationType != tt.wantType {
				t.Errorf("OperationType = %d, want %d", got.OperationType, tt.wantType)
			}
		})
	}
}

// The paths under a key are fixed by the layout, and the longest key with the longest
// file of ours must fit into the 1024 bytes that S3 allows for a path.
func TestLayout(t *testing.T) {
	paths := map[string]string{
		pointObject("visits/42"):            "visits/42/0.bin",
		lineObject("visits/42", 1):          "visits/42/0000000001.bin",
		lineObject("visits/42", 1234567):    "visits/42/0001234567.bin",
		lineObject("visits/42", 9999999999): "visits/42/9999999999.bin",
		manifestObject("visits/42"):         "visits/42/manifest.json",
	}
	for got, want := range paths {
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
	}
	longest := strings.Repeat("k", maxKeyLength)
	for _, path := range []string{pointObject(longest), lineObject(longest, 9999999999), manifestObject(longest)} {
		if len(path) > 1024 {
			t.Errorf("a path of the longest key has %d bytes, S3 allows 1024", len(path))
		}
	}
}

// The names of NimbusDb's own files are refused as path segments, exactly and
// case-sensitively, wherever they are in the key and for every operation.
func TestReservedSegments(t *testing.T) {
	reserved := []string{
		"manifest.json", "0.bin", "7.bin", "0000000001.bin", "12345678901234567890.bin",
		"a/0.bin", "0.bin/a", "a/manifest.json/b", "/manifest.json", "a/b/42.bin",
	}
	allowed := []string{
		"x0.bin", "0.bin2", "0.BIN", "Manifest.json", ".bin", "0x.bin", "0.bin.bak", "-1.bin", "1 .bin",
		"manifest.jso", "manifest.json2", "amanifest.json", "manifest", "0", "bin", "1.2.bin",
		"\u0661.bin", "a/x0.bin/b", "0.binx/manifest.jsonx",
	}
	for _, operationType := range []string{"0", "1", "2", "3"} {
		for _, key := range reserved {
			msg := shardRequest("", "type", operationType, "bucketName", "my-bucket", "partitionKey", key)
			if _, err := ExtractShardOperationHeaders(msg); !errors.Is(err, errKeyReserved) {
				t.Errorf("type %s, key %q: error = %v, want %v", operationType, key, err, errKeyReserved)
			}
		}
		for _, key := range allowed {
			msg := shardRequest("", "type", operationType, "bucketName", "my-bucket", "partitionKey", key)
			if _, err := ExtractShardOperationHeaders(msg); err != nil {
				t.Errorf("type %s, key %q: error = %v, want none", operationType, key, err)
			}
		}
	}
}

func TestExtractShardOperationHeaders_MessageWithoutHeaders(t *testing.T) {
	_, err := ExtractShardOperationHeaders(&nats.Msg{Subject: "nimbus.shards.0.op"})
	if !errors.Is(err, errMissingType) {
		t.Fatalf("error = %v, want %v", err, errMissingType)
	}
}

func TestFailure(t *testing.T) {
	resp := failure(ErrorCodeNotFound, `it is "gone"`)
	if resp.status != 404 || string(resp.body) != `{"error":"it is \"gone\"","status":404}` {
		t.Errorf("failure = %d %s", resp.status, resp.body)
	}
}

func TestNewStatusHeaders_CoversEveryStatus(t *testing.T) {
	headers := newStatusHeaders()
	for status, want := range map[int]string{
		SuccessCode: "200", ErrorCodeBadRequest: "400", ErrorCodeForbidden: "403", ErrorCodeNotFound: "404", ErrorCodeConflict: "409",
		ErrorCodeTooLarge: "413", ErrorCodeInternalServerError: "500", ErrorCodeUnavailable: "503",
	} {
		if got := headers[status].Get(StatusHeader); got != want {
			t.Errorf("header for %d = %q, want %q", status, got, want)
		}
	}
}
