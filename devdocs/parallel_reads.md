# Parallel Reads in Line Partitions

Line partitions store multiple files by definition. A manifest file is stored at the root of partition path on blob storage. The manifest simply contains the list of files, and it is cached using [Ristretto](https://github.com/dgraph-io/ristretto). This document walks over how the files are read in parallel and how results are streamed. 

## Manifest Data Structure

