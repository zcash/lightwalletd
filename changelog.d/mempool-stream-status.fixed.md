`GetMempoolStream` returned an error from the backend with the gRPC code
`Unknown`. It now returns `Internal`, as `GetMempoolTx` does.
