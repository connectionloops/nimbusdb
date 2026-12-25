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

// ShardOperationHeaders contains the extracted headers from a shard operation request.
type ShardOperationHeaders struct {
	// OperationType is the value of the "type" header: PointWrite, PointRead,
	// CollectionWrite or CollectionRead. It is unknownOperationType when the header
	// is missing or not one of these.
	OperationType int
	// FileName is the normalised object name: the "fileName" header without its
	// one optional leading slash.
	FileName string
	// BucketName is the validated "bucketName" header.
	BucketName string
	// Overwrite is the "overwrite" header. False turns a write into a create-only write.
	Overwrite bool
	// PartitionKey is the validated "partitionKey" header. The client has chosen the
	// shard with it, see ShardOf.
	PartitionKey string
}
