package db

import "strconv"

// The layout of the object store. Everything a key owns lives under the key as a
// prefix, and the last path segment is always one of ours:
//
//	{key}/0.bin            the point object
//	{key}/0000000001.bin   the first object of the line, then 0000000002.bin and so on
//	{key}/manifest.json    the manifest of the line
//
// The key is the normalised partition key. Because NimbusDb adds the last segment itself,
// the paths of two different keys can never be equal, and "a" and "a/b" can both exist.
// S3 limits a path to 1024 bytes, which is why a key may have at most maxKeyLength.
const (
	pointFile    = "/0.bin"
	manifestFile = "/manifest.json"
	// lineDigits is the number of digits in the name of a line file. Shorter numbers
	// are filled up with zeros, so that a listing shows the files in the order of the line.
	lineDigits = 10
)

// pointObject returns the path of the point object of a key.
func pointObject(key string) string {
	return key + pointFile
}

// lineObject returns the path of one object of the line of a key.
//
// params:
//   - key: The normalised partition key
//   - position: The position in the line, from 1
func lineObject(key string, position int64) string {
	digits := strconv.FormatInt(position, 10)
	zeros := "0000000000"[:max(0, lineDigits-len(digits))]
	return key + "/" + zeros + digits + ".bin"
}

// manifestObject returns the path of the manifest of the line of a key.
func manifestObject(key string) string {
	return key + manifestFile
}
