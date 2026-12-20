// Package wasmfixtures embeds the compiled WASM contracts used by the tests.
//
// The regression suite loads these contracts by file path (see
// test/regression/cmd/operations.go), while the simulation actors run as a
// built binary/image where a CWD-relative fixture path would not resolve. The
// simulation module has a replace directive onto the root module, so it imports
// this package to carry the bytes inside the binary instead of vendoring a
// second copy of the .wasm file.
package wasmfixtures

import _ "embed"

// CounterWASM is the compiled counter contract fixture (counter.wasm).
//
//go:embed counter.wasm
var CounterWASM []byte
