//
// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
//

package cloud

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResizeRetryDoesNotRepeatMoldMutation(t *testing.T) {
	var resizeCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("command") {
		case "listVolumes":
			fmt.Fprint(w, `{"listvolumesresponse":{"count":1,"volume":[{"id":"fixture","state":"Ready","size":2147483648}]}}`)
		case "resizeVolume":
			resizeCalls.Add(1)
			http.Error(w, "volume was already resized", http.StatusConflict)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", VerifySSL: true})
	for _, size := range []int64{2, 1} {
		if err := client.ExpandVolume(context.Background(), "fixture", size); err != nil {
			t.Fatalf("retry for %d GiB failed: %v", size, err)
		}
	}
	if resizeCalls.Load() != 0 {
		t.Fatal("retry must preserve already expanded storage")
	}
}

func TestStorageTransportErrorsOmitSignedRequest(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	client := New(&Config{APIURL: server.URL, APIKey: "fixture-key", SecretKey: "fixture-secret", VerifySSL: true})
	_, err := client.GetVolumeByName(context.Background(), "fixture")
	if err == nil || !strings.Contains(err.Error(), "request to Mold API failed") || strings.Contains(err.Error(), "fixture-key") || strings.Contains(strings.ToLower(err.Error()), "signature=") {
		t.Fatalf("storage transport error must not contain a signed request: %v", err)
	}
}
