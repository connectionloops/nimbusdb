package db

// ShardsResponse represents the response for shard count queries.
type ShardsResponse struct {
	// ShardCount is the total number of shards in the cluster.
	ShardCount int `json:"shardCount"`
}

// StatusResponse is the JSON body of every reply that does not carry object data:
// the answer to a successful write and every failure.
type StatusResponse struct {
	// Error is a human readable description of the failure, empty on success.
	// The wording is not part of the contract; clients decide by Status.
	Error string `json:"error"`
	// Status is the status code, the same value as in the nimbusStatus header.
	Status int `json:"status"`
}

// LineWriteResponse is the JSON body of the reply to a successful line write.
type LineWriteResponse struct {
	// Error is always empty. It is there so that every JSON reply has the same first fields.
	Error string `json:"error"`
	// Status is the status code, the same value as in the nimbusStatus header.
	Status int `json:"status"`
	// Position is the place of the written object in its line, counted from 1.
	Position int64 `json:"position"`
}

// ShardOperationHeaders contains the extracted headers from a shard operation request.
type ShardOperationHeaders struct {
	// OperationType is the value of the "type" header: PointWrite, PointRead,
	// LineWrite or LineRead. It is unknownOperationType when the header
	// is missing or not one of these.
	OperationType int
	// FileName is the normalised object name: the "fileName" header without its
	// one optional leading slash.
	FileName string
	// BucketName is the validated "bucketName" header.
	BucketName string
	// Overwrite is the "overwrite" header. False turns a write into a create-only write.
	Overwrite bool
}
