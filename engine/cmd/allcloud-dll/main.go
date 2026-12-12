// Command allcloud-dll builds the AllCloud engine as a DLL that the desktop
// app loads into its own process (go build -buildmode=c-shared).
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"unsafe"

	"github.com/BxiiDN/AllClouds/engine/internal/host"
)

var version = "dev"

func result(v any, err error) *C.char {
	var b []byte
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": err.Error()})
	} else {
		b, _ = json.Marshal(v)
	}
	return C.CString(string(b))
}

// AllCloudStart starts the engine. opts is JSON (host.Options). The result
// is JSON: {"url","user","pass"} or {"error"}; free it with AllCloudFree.
//
//export AllCloudStart
func AllCloudStart(opts *C.char) *C.char {
	var o host.Options
	if err := json.Unmarshal([]byte(C.GoString(opts)), &o); err != nil {
		return result(nil, err)
	}
	info, err := host.Start(o, version, nil)
	return result(info, err)
}

// AllCloudStop unmounts all drives safely and stops the engine.
//
//export AllCloudStop
func AllCloudStop() { host.Stop() }

// AllCloudAuthorizeDrive runs the Google sign-in in the default browser.
// Result: {"blob"} or {"error"}.
//
//export AllCloudAuthorizeDrive
func AllCloudAuthorizeDrive(clientID, clientSecret *C.char) *C.char {
	blob, err := host.AuthorizeDrive(C.GoString(clientID), C.GoString(clientSecret))
	return result(map[string]string{"blob": blob}, err)
}

// AllCloudVersion returns the engine version (free with AllCloudFree).
//
//export AllCloudVersion
func AllCloudVersion() *C.char { return C.CString(version) }

// AllCloudFree frees a string returned by this library.
//
//export AllCloudFree
func AllCloudFree(p *C.char) { C.free(unsafe.Pointer(p)) }

func main() {}
