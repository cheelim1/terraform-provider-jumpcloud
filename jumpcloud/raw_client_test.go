package jumpcloud

// rawFor builds the rawClient the raw helpers take, for a test server and a
// default header set.
func rawFor(basePath string, headers map[string]string) rawClient {
	return rawClient{BasePath: basePath, Headers: headers}
}
