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

// Package cloud contains CloudStack related
// functions.
package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSharedFSActivationReusesBackingData(t *testing.T) {
	enabled, created, acl := false, false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := r.FormValue("command")
		response := map[string]interface{}{}
		row := func(key string, values ...map[string]interface{}) {
			response[key] = values
			response["count"] = len(values)
		}
		switch api {
		case "listSharedFileSystems":
			row("sharedfilesystem", map[string]interface{}{"id": "fs", "name": "existing-share", "volumeid": "data", "virtualmachineid": "storage-vm"})
		case "listStorageServiceInstances":
			row("storageserviceinstance", map[string]interface{}{"id": "instance", "virtualmachineid": "storage-vm"})
		case "listVirtualMachines":
			ip := "10.0.0.5"
			if r.FormValue("id") == "worker" {
				ip = "10.0.0.10"
			}
			row("virtualmachine", map[string]interface{}{"id": r.FormValue("id"), "nic": []map[string]interface{}{{"networkid": "net", "ipaddress": ip}}})
		case "listVolumes":
			row("volume", map[string]interface{}{"id": "data", "virtualmachineid": "storage-vm"})
		case "listStorageServiceProtocols":
			if enabled {
				row("storageserviceprotocol", map[string]interface{}{"protocol": "NFS", "enabled": true})
			}
		case "preflightStorageServiceConfiguration":
			response["configurationpreflight"] = map[string]interface{}{"status": "READY", "revision": 1}
		case "enableStorageServiceProtocol":
			enabled = true
		case "listStorageNfsExports":
			if created {
				row("storagenfsexport", map[string]interface{}{"id": "export", "name": "pvc-data", "volumeid": "data"})
			}
		case "createStorageNfsExport":
			if r.FormValue("volumeid") != "data" || r.FormValue("importmode") != "MOUNT_EXISTING" {
				t.Errorf("existing activation did not preserve its DATA: %s", r.FormValue("importmode"))
			}
			created = true
		case "listStorageNfsAcls":
			if acl {
				row("storagenfsacl", map[string]interface{}{"principal": "10.0.0.10"})
			}
		case "createStorageNfsAcl":
			if r.FormValue("principal") != "10.0.0.10" {
				t.Errorf("wrong client principal: %s", r.FormValue("principal"))
			}
			acl = true
		default:
			t.Errorf("existing activation called unexpected API %s", api)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{strings.ToLower(api) + "response": response})
	}))
	defer server.Close()

	c := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", VerifySSL: true}).(SharedFSConnector)
	ref := SharedFSReference{ID: "fs", BackingID: "data", Protocol: "nfs", Mode: "sharedfs-existing"}
	for range 2 {
		got, err := c.PublishSharedFS(context.Background(), ref, "worker", nil)
		if err != nil || got.Share != "/pvc-data" || got.Server != "10.0.0.5" {
			t.Fatalf("unexpected activation receipt: %+v, %v", got, err)
		}
	}
	if !enabled || !created || !acl {
		t.Fatal("the selected protocol, export and ACL must be active")
	}
	if err := c.DeleteSharedFS(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
}
