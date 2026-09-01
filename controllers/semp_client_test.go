/*
Copyright 2023 Solace Corporation

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"net/http"
	"testing"
)

func TestNewSempClientSharesOneTransportPerTlsMode(t *testing.T) {
	for _, tlsSkipVerify := range []bool{false, true} {
		first := NewSempClient("https://broker-a:1943", "u", "p", tlsSkipVerify).httpClient.Transport
		second := NewSempClient("https://broker-b:1943", "u", "p", tlsSkipVerify).httpClient.Transport
		if first != second {
			t.Errorf("tlsSkipVerify=%v: each client got its own transport, which leaks an idle connection pool per reconcile", tlsSkipVerify)
		}
		transport, ok := first.(*http.Transport)
		if !ok {
			t.Fatalf("tlsSkipVerify=%v: expected an *http.Transport, got %T", tlsSkipVerify, first)
		}
		if transport.IdleConnTimeout == 0 {
			t.Errorf("tlsSkipVerify=%v: idle connections never time out", tlsSkipVerify)
		}
		if transport.TLSClientConfig.InsecureSkipVerify != tlsSkipVerify {
			t.Errorf("tlsSkipVerify=%v: transport verifies differently than requested", tlsSkipVerify)
		}
	}
	if NewSempClient("https://broker-a:1943", "u", "p", false).httpClient.Transport ==
		NewSempClient("https://broker-a:1943", "u", "p", true).httpClient.Transport {
		t.Error("verifying and non-verifying clients share a transport")
	}
}
