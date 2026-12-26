package functional

import (
	"strings"
	"testing"

	"nimbusdb-e2e/harness"
)

// longName returns a valid object name of exactly this many bytes, in path segments that every storage accepts.
func longName(size int) string {
	return strings.Repeat("segment/", size/8+1)[:size-1] + "x"
}

// longMultiByteName does the same with characters of three bytes, so that it has far fewer characters than bytes.
func longMultiByteName(size int) string {
	const segment = "数据数据/"
	name := strings.Repeat(segment, size/len(segment)-1)
	return name + strings.Repeat("x", size-len(name))
}

// TestValidFileNames proves that unusual but valid names are stored under exactly that key.
func TestValidFileNames(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for title, name := range map[string]string{
		"one letter":             "a",
		"one digit":              "0",
		"digits first":           "2026-12-24/1",
		"punctuation only":       "-/_/+/=/,/:/;",
		"capital letters":        "README/Data.JSON",
		"ends with a dot":        "a./b.",
		"three dots":             ".../f",
		"no white space, though": "\u180e\u2060\ufeff",
		"private use":            "\ue000\U000f0000",
		"replacement character":  "a\ufffdb",
		"soft hyphen":            "a\u00adb",
		"deep path":              "a/b/c/d/e/f/g.txt",
		"dots inside":            "a..b/...c/.hidden/d.",
		"spaces inside":          "my file (final).txt",
		"URL syntax":             "a?b=c&d#e%20f+g;h=i",
		"looks encoded":          "a%2Fb%00c",
		"quotes and XML":         `<a href="x">'&amp;'</a>`,
		"shell syntax":           "$(rm -rf *)|`ls`~!@^{}[]",
		"NATS wildcards":         "a.*.>",
		"accents, composed":      "caf\u00e9",
		"accents, decomposed":    "cafe\u0301",
		"Chinese":                "数据/文件.txt",
		"Arabic":                 "ملف/بيانات",
		"emoji sequence":         "👩‍👩‍👧‍👦/🏳️‍🌈",
		"255 byte segment":       strings.Repeat("s", 255),
		"1000 bytes":             longName(1000),
		"1000 bytes, multi-byte": longMultiByteName(1000),
		"zero width space":       "\u200b",
		"white space segment":    "a/\u2003/b",
		"almost a point":         "a/x0.bin/0.bin2/0.BIN/0.bin.",
		"almost a line file":     "0000000001/0000000001.bi/00000x0001.bin/0000000001-bin",
		"almost a manifest":      "Manifest.json/manifest.json2/xmanifest.json/manifest-json/manifest",
		"no digit before .bin":   ".bin/-1.bin/1.2.bin/+1.bin/a.bin/1 .bin",
		"digits beyond ASCII":    "\u0663.bin/\uff11.bin/\u00b2.bin",
		"1000 bytes and a slash": "/" + longName(999) + "y",
	} {
		t.Run(title, func(t *testing.T) {
			db := db.For(t)
			body := []byte(title)
			db.Write(bucket, name, body).IsAcknowledged()
			db.Read(bucket, name).Returns(body)
			db.LineWrite(bucket, name, []byte("in a line")).IsStoredAt(1)
			db.LineRead(bucket, name).Holds([]byte("in a line")).EndsWith(2, true)
			db.Storage.Holds(bucket, harness.Point(name), body)
			db.Storage.Holds(bucket, harness.LineFile(name, 1), []byte("in a line"))
		})
	}
}

// TestUnicodeFormsStayDistinct proves that names are compared as bytes and never normalised.
func TestUnicodeFormsStayDistinct(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	db.Write(bucket, "\u00e9", []byte("composed")).IsAcknowledged()
	db.Read(bucket, "e\u0301").FailsWith(harness.NotFound)
	db.Write(bucket, "e\u0301", []byte("decomposed")).IsAcknowledged()
	db.Read(bucket, "\u00e9").Returns([]byte("composed"))
}

// TestOneLeadingSlashIsIgnored proves that /a and a are the same object for every operation.
func TestOneLeadingSlashIsIgnored(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "/a/b", []byte("with slash")).IsAcknowledged()
	db.Read(bucket, "a/b").Returns([]byte("with slash"))
	db.Write(bucket, "a/b", []byte("without slash")).IsAcknowledged()
	db.Read(bucket, "/a/b").Returns([]byte("without slash"))
	db.Write(bucket, "/a/b", []byte("again"), harness.CreateOnly()).FailsWith(harness.Conflict)
	db.Storage.Holds(bucket, harness.Point("a/b"), []byte("without slash"))

	line := harness.NumberedObjects(1, 4)
	for i, name := range []string{"/a/b", "a/b", "/a/b", "a/b"} {
		db.LineWrite(bucket, name, line[i]).IsStoredAt(i + 1)
	}
	db.LineRead(bucket, "/a/b").Holds(line...)
	db.LineRead(bucket, "a/b").Holds(line...)
}

// refusedOnEveryShard sends reads and writes that must be answered with 400 to every shard. A server that accepts what it
// must refuse, or repairs it first, would serve it on one of them. On a single shard the answer could be 400 only because
// that is another shard than the server expects.
func refusedOnEveryShard(db *harness.DB, bucket, file string, options ...harness.Option) {
	for shard := range db.Shards {
		change := append([]harness.Option{harness.OnShard(shard)}, options...)
		db.Read(bucket, file, change...).FailsWith(harness.BadRequest)
		db.Write(bucket, file, []byte("x"), change...).FailsWith(harness.BadRequest)
		db.Write(bucket, file, []byte("x"), append(change, harness.CreateOnly())...).FailsWith(harness.BadRequest)
		db.LineWrite(bucket, file, []byte("x"), change...).FailsWith(harness.BadRequest)
		db.LineRead(bucket, file, change...).FailsWith(harness.BadRequest, 0)
	}
}

// TestInvalidFileNames proves that every forbidden name is refused for reads and writes.
func TestInvalidFileNames(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for title, name := range map[string]string{
		"only a slash":                "/",
		"two leading slashes":         "//a",
		"trailing slash":              "a/",
		"slash on both sides":         "/a/",
		"empty segment":               "a//b",
		"dot":                         ".",
		"dot dot":                     "..",
		"slash dot dot":               "/..",
		"traversal at the start":      "../secret",
		"traversal in the middle":     "a/../../secret",
		"traversal at the end":        "a/..",
		"dot segment":                 "a/./b",
		"backslash":                   `a\b`,
		"backslash traversal":         `..\secret`,
		"NUL":                         "a\x00b",
		"tab":                         "a\tb",
		"escape":                      "a\x1bb",
		"DEL":                         "a\x7fb",
		"C1 control":                  "a\u0085b",
		"invalid UTF-8":               "a\xff\xfeb",
		"truncated UTF-8":             "a\xe2\x82",
		"overlong UTF-8 slash":        "a\xc0\xafb",
		"UTF-8 surrogate":             "a\xed\xa0\x80b",
		"1001 bytes":                  longName(1001),
		"1001 bytes and a slash":      "/" + longName(1001),
		"1001 bytes, multi-byte":      longMultiByteName(1001),
		"few characters, many bytes":  longMultiByteName(2400),
		"space":                       " ",
		"em space":                    "\u2003",
		"no-break spaces":             "\u00a0\u202f",
		"many kinds of space":         "\u1680\u2028\u2029\u205f\u3000",
		"slash and em space":          "/\u2003",
		"point file":                  "0.bin",
		"slash and point file":        "/0.bin",
		"point file at the end":       "a/0.bin",
		"point file as a folder":      "0.bin/a",
		"point file in the middle":    "a/b/0.bin/c",
		"one digit":                   "a/7.bin",
		"line file":                   "a/0000000001.bin",
		"line file as a folder":       "0000000001.bin/a",
		"more digits than a line has": "a/" + strings.Repeat("9", 40) + ".bin",
		"manifest":                    "manifest.json",
		"slash and manifest":          "/manifest.json",
		"manifest at the end":         "a/manifest.json",
		"manifest in the middle":      "a/manifest.json/b",
	} {
		t.Run(title, func(t *testing.T) {
			refusedOnEveryShard(db.For(t), bucket, name)
		})
	}
	if stored := db.Storage.Versions(bucket); len(stored) != 0 {
		t.Errorf("refused writes were stored: %v", stored)
	}
}

// TestEveryControlCharacterAndWhiteSpaceIsRefused goes through both Unicode properties completely, because an
// implementation may use a shorter list of its own.
func TestEveryControlCharacterAndWhiteSpaceIsRefused(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	for code := range rune(0xa0) {
		// CR and LF end a header, so they never arrive.
		if (code < 0x20 || code >= 0x7f) && code != '\r' && code != '\n' {
			refusedOnEveryShard(db, bucket, "a"+string(code)+"b")
		}
	}
	for _, space := range " \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000" {
		refusedOnEveryShard(db, bucket, string(space))
		refusedOnEveryShard(db, bucket, "/"+string(space)+string(space))
	}
}

// TestInvalidBucketNames proves that the strict S3 rules apply before the storage is asked.
func TestInvalidBucketNames(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	for title, bucket := range map[string]string{
		"two characters":   "ab",
		"64 characters":    strings.Repeat("a", 64),
		"upper case":       "Nimbus-data",
		"underscore":       "nimbus_data",
		"IP address":       "192.168.1.1",
		"two dots":         "nimbus..data",
		"dot and hyphen":   "nimbus.-data",
		"hyphen and dot":   "nimbus-.data",
		"starts with dash": "-nimbus",
		"ends with dash":   "nimbus-",
		"starts with dot":  ".nimbus",
		"ends with dot":    "nimbus.",
		"slash":            "nimbus/data",
		"traversal":        "../nimbus",
		"space inside":     "nimbus data",
		"Unicode":          "nimbüs",
		"control":          "nimbus\x01data",
		"storage internal": ".minio.sys",
	} {
		t.Run(title, func(t *testing.T) {
			db := db.For(t)
			db.Write(bucket, "f", []byte("x")).FailsWith(harness.BadRequest)
			db.Read(bucket, "f").FailsWith(harness.BadRequest)
			db.LineWrite(bucket, "f", []byte("x")).FailsWith(harness.BadRequest)
			db.LineRead(bucket, "f").FailsWith(harness.BadRequest, 0)
		})
	}
}

// TestValidBucketNames proves that every kind of name that the rules allow passes. The buckets do not exist, so 404 is
// the proof. The key of this server may use any bucket.
func TestValidBucketNames(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(nil).Connect()
	for _, bucket := range []string{
		"abc", "a-b", "a.b", "a1b", "123", "0-0", "1.2.3", "1a.b2", "9lives", "a--b", "a-1.b-2.c-3", "v1.2.3.4.5",
		strings.Repeat("a", 63), strings.Repeat("9", 63), "a" + strings.Repeat("-", 61) + "z", strings.Repeat("a.", 31) + "a",
	} {
		db.Read(bucket, "f").FailsWith(harness.NotFound)
		db.Write(bucket, "f", []byte("x")).FailsWith(harness.NotFound)
		db.LineWrite(bucket, "f", []byte("x")).FailsWith(harness.NotFound)
		db.LineRead(bucket, "f").FailsWith(harness.NotFound, 0)
	}
}

// TestNamesTheStorageRejects covers names that pass the documented rules but that the storage itself refuses, such as a
// path segment over 255 bytes. No retry can help, so the answer is 400 like for any other invalid name.
func TestNamesTheStorageRejects(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	for _, name := range []string{strings.Repeat("s", 256), "folder/" + strings.Repeat("s", 256) + "/file"} {
		db.Write(bucket, name, []byte("x")).FailsWith(harness.BadRequest)
		db.Write(bucket, name, []byte("x"), harness.CreateOnly()).FailsWith(harness.BadRequest)
		db.Read(bucket, name).FailsWith(harness.BadRequest)
		db.LineWrite(bucket, name, []byte("x")).FailsWith(harness.BadRequest)
		db.LineRead(bucket, name).FailsWith(harness.BadRequest, 0)
	}
}
