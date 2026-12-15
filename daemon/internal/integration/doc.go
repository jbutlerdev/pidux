// Package integration holds the cross-repo contract tests for pidux protocol
// v2 (docs/protocol-v2.md): a real piduxd (api.New + Handler, real sqlite,
// real hub, real hosted.Manager driving a fake pi child) on a real loopback
// listener, driven over real HTTP and real websockets like a client would.
//
// Everything lives in _test.go files except this package clause, so nothing
// here ships in the daemon binary.
package integration
