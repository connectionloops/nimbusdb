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
		{"write", []string{"type", "0", "bucketName", "my-bucket", "fileName", "dir/file", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointWrite, "dir/file", "my-bucket", true, "tenant-8"}},
		{"write with leading slash", []string{"type", "0", "bucketName", "my-bucket", "fileName", "/dir/file", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointWrite, "dir/file", "my-bucket", true, "tenant-8"}},
		{"write overwrite true", []string{"type", "0", "bucketName", "my-bucket", "fileName", "f", "overwrite", "true", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", true, "tenant-8"}},
		{"write overwrite false", []string{"type", "0", "bucketName", "my-bucket", "fileName", "f", "overwrite", "false", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", false, "tenant-8"}},
		{"read", []string{"type", "1", "bucketName", "my-bucket", "fileName", "f", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, "tenant-8"}},
		{"read ignores overwrite", []string{"type", "1", "bucketName", "my-bucket", "fileName", "f", "overwrite", "nonsense", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, "tenant-8"}},
		{"collection write needs only the type", []string{"type", "2"},
			ShardOperationHeaders{CollectionWrite, "", "", true, ""}},
		{"collection read needs only the type", []string{"type", "3", "fileName", "//"},
			ShardOperationHeaders{CollectionRead, "", "", true, ""}},
		{"unicode name", []string{"type", "1", "bucketName", "my-bucket", "fileName", "dir/日本語 file.txt", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, "dir/日本語 file.txt", "my-bucket", true, "tenant-8"}},
		{"dots inside segments", []string{"type", "1", "bucketName", "my.bucket", "fileName", "a.b/..c/d../.e", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, "a.b/..c/d../.e", "my.bucket", true, "tenant-8"}},
		{"white space around a name", []string{"type", "1", "bucketName", "my-bucket", "fileName", " a ", "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, " a ", "my-bucket", true, "tenant-8"}},
		{"longest partition key", []string{"type", "1", "bucketName", "my-bucket", "fileName", "f", "partitionKey", strings.Repeat("k", 1024)},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, strings.Repeat("k", 1024)}},
		{"longest partition key in bytes", []string{"type", "1", "bucketName", "my-bucket", "fileName", "f", "partitionKey", strings.Repeat("ü", 512)},
			ShardOperationHeaders{PointRead, "f", "my-bucket", true, strings.Repeat("ü", 512)}},
		{"partition key of one byte", []string{"type", "0", "bucketName", "my-bucket", "fileName", "f", "partitionKey", "a"},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", true, "a"}},
		{"partition key with anything but control characters", []string{"type", "0", "bucketName", "my-bucket", "fileName", "f", "partitionKey", ` a/../b\ 東京//. `},
			ShardOperationHeaders{PointWrite, "f", "my-bucket", true, ` a/../b\ 東京//. `}},
		{"collection read ignores a bad partition key", []string{"type", "3", "partitionKey", "a\nb"},
			ShardOperationHeaders{CollectionRead, "", "", true, ""}},
		{"longest name", []string{"type", "1", "bucketName", "my-bucket", "fileName", "/" + strings.Repeat("a", 1024), "partitionKey", "tenant-8"},
			ShardOperationHeaders{PointRead, strings.Repeat("a", 1024), "my-bucket", true, "tenant-8"}},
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
		headers := map[string]string{"type": "0", "bucketName": "my-bucket", "fileName": "file", "partitionKey": "tenant-8"}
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
		{"type header in other case", []string{"Type", "0", "bucketName", "my-bucket", "fileName", "file"}, errMissingType, unknownOperationType},
		{"no bucket", valid("bucketName", ""), errMissingBucket, PointWrite},
		{"bucket too short", valid("bucketName", "ab"), errInvalidBucket, PointWrite},
		{"bucket upper case", valid("bucketName", "My-Bucket"), errInvalidBucket, PointWrite},
		{"bucket with slash", valid("bucketName", "bucket/other"), errInvalidBucket, PointWrite},
		{"bucket with underscore", valid("bucketName", "my_bucket"), errInvalidBucket, PointWrite},
		{"bucket like an IP address", valid("bucketName", "192.168.1.1"), errInvalidBucket, PointWrite},
		{"no file", valid("fileName", ""), errMissingFile, PointWrite},
		{"file is only a slash", valid("fileName", "/"), errMissingFile, PointWrite},
		{"file is a space", valid("fileName", " "), errFileBlank, PointWrite},
		{"file is a slash and a space", valid("fileName", "/ "), errFileBlank, PointWrite},
		{"file is a no-break space", valid("fileName", "\u00a0"), errFileBlank, PointWrite},
		{"file is Unicode white space", valid("fileName", "\u2003\u3000 \u2028"), errFileBlank, PointWrite},
		{"file too long", valid("fileName", strings.Repeat("a", 1025)), errFileTooLong, PointWrite},
		{"file not UTF-8", valid("fileName", "a\xffb"), errFileNotUTF8, PointWrite},
		{"file with newline", valid("fileName", "a\nb"), errFileCharacters, PointWrite},
		{"file with NUL", valid("fileName", "a\x00b"), errFileCharacters, PointWrite},
		{"file with DEL", valid("fileName", "a\x7fb"), errFileCharacters, PointWrite},
		{"file with C1 control", valid("fileName", "a\u0085b"), errFileCharacters, PointWrite},
		{"file with backslash", valid("fileName", `a\b`), errFileCharacters, PointWrite},
		{"file with two leading slashes", valid("fileName", "//a"), errFileSegments, PointWrite},
		{"file with empty segment", valid("fileName", "a//b"), errFileSegments, PointWrite},
		{"file with trailing slash", valid("fileName", "a/"), errFileSegments, PointWrite},
		{"file is dot", valid("fileName", "."), errFileSegments, PointWrite},
		{"file with dot segment", valid("fileName", "a/./b"), errFileSegments, PointWrite},
		{"file with dot-dot segment", valid("fileName", "a/../b"), errFileSegments, PointWrite},
		{"file ends with dot-dot", valid("fileName", "/a/.."), errFileSegments, PointWrite},
		{"overwrite is a word", valid("overwrite", "maybe"), errInvalidOverwrite, PointWrite},
		{"overwrite is 1", valid("overwrite", "1"), errInvalidOverwrite, PointWrite},
		{"overwrite is 0", valid("overwrite", "0"), errInvalidOverwrite, PointWrite},
		{"overwrite is T", valid("overwrite", "T"), errInvalidOverwrite, PointWrite},
		{"overwrite is f", valid("overwrite", "f"), errInvalidOverwrite, PointWrite},
		{"overwrite is True", valid("overwrite", "True"), errInvalidOverwrite, PointWrite},
		{"overwrite is FALSE", valid("overwrite", "FALSE"), errInvalidOverwrite, PointWrite},
		{"no partition key", valid("partitionKey", ""), errMissingKey, PointWrite},
		{"no partition key on a read", []string{"type", "1", "bucketName", "my-bucket", "fileName", "file"}, errMissingKey, PointRead},
		{"partition key header in other case", []string{"type", "1", "bucketName", "my-bucket", "fileName", "file", "PartitionKey", "tenant-8"}, errMissingKey, PointRead},
		{"partition key too long", valid("partitionKey", strings.Repeat("k", 1025)), errKeyTooLong, PointWrite},
		{"partition key too long in bytes", valid("partitionKey", strings.Repeat("ü", 513)), errKeyTooLong, PointWrite},
		{"partition key not UTF-8", valid("partitionKey", "a\xffb"), errKeyNotUTF8, PointWrite},
		{"partition key with newline", valid("partitionKey", "a\nb"), errKeyCharacters, PointWrite},
		{"partition key with NUL", valid("partitionKey", "a\x00b"), errKeyCharacters, PointWrite},
		{"partition key with DEL", valid("partitionKey", "a\x7fb"), errKeyCharacters, PointWrite},
		{"partition key with C1 control", valid("partitionKey", "a\u0085b"), errKeyCharacters, PointWrite},
		{"overwrite is checked before the partition key", []string{"type", "0", "bucketName", "my-bucket", "fileName", "file", "overwrite", "maybe"}, errInvalidOverwrite, PointWrite},
		{"file name is checked before the partition key", []string{"type", "0", "bucketName", "my-bucket", "fileName", "a//b"}, errFileSegments, PointWrite},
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
		ErrorCodeTooLarge: "413", ErrorCodeInternalServerError: "500", ErrorCodeNotImplemented: "501", ErrorCodeUnavailable: "503",
	} {
		if got := headers[status].Get(StatusHeader); got != want {
			t.Errorf("header for %d = %q, want %q", status, got, want)
		}
	}
}
