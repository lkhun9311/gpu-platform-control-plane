package gateway

// SharedStoreRefusal names the per-process feature that makes a gateway on the shared store refuse a request to these backends, or returns empty.
//
// It asks the rule the request path applies, so the compatibility page built from it cannot describe another one.
func SharedStoreRefusal(targets []*BackendRef) string {
	return (&Server{sharedStore: true}).singleGatewayFeature(targets)
}
