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
	"sync/atomic"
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
			row("sharedfilesystem", map[string]interface{}{"id": "fs", "state": sharedReady, "name": "existing-share", "volumeid": "data", "virtualmachineid": "storage-vm"})
		case "listStorageServiceInstances":
			row("storageserviceinstance", map[string]interface{}{"id": "instance", "virtualmachineid": "storage-vm"})
		case "listVirtualMachines":
			ip := "10.0.0.5"
			if r.FormValue("id") == "worker" {
				ip = "10.0.0.10"
			}
			row("virtualmachine", map[string]interface{}{"id": r.FormValue("id"), "state": "Running", "nic": []map[string]interface{}{{"networkid": "net", "ipaddress": ip}}})
		case sharedListVolumes:
			row("volume", map[string]interface{}{"id": "data", "virtualmachineid": "storage-vm"})
		case "listStorageServiceProtocols":
			if enabled {
				row("storageserviceprotocol", map[string]interface{}{"protocol": "NFS", "enabled": true})
			}
		case "preflightStorageServiceConfiguration":
			response["configurationpreflight"] = map[string]interface{}{"status": sharedPreflightReady, "revision": 1}
		case sharedEnableProtocol:
			enabled = true
		case "listStorageNfsExports":
			if created {
				state, path := activationState(acl)
				row("storagenfsexport", map[string]interface{}{"id": "export", "name": "pvc-data", "volumeid": "data", "state": state, "pathstatus": path})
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

	c, ok := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", VerifySSL: true}).(SharedFSConnector)
	if !ok {
		t.Fatal("the cloud connector must support SharedFS")
	}
	ref := SharedFSReference{ID: "fs", BackingID: "data", Protocol: SharedFSNFS, Mode: SharedFSExisting}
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

func TestSharedFSReuseCreatesOnlyOneNewDataVolume(t *testing.T) {
	const diskSize = 1 << 30
	created := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := r.FormValue("command")
		result := map[string]interface{}{}
		row := func(key string, values ...map[string]interface{}) {
			result[key], result["count"] = values, len(values)
		}
		switch api {
		case "listKubernetesClusters":
			row("kubernetescluster", map[string]interface{}{"id": "cluster", "networkid": "net", "zoneid": "zone"})
		case "listSharedFileSystems":
			row("sharedfilesystem", map[string]interface{}{"id": "fs", "name": "existing-nfs", "state": sharedReady, "volumeid": "original-data", "virtualmachineid": "storage-vm"})
		case "listStorageServiceInstances":
			row("storageserviceinstance", map[string]interface{}{"id": "instance", "virtualmachineid": "storage-vm"})
		case "listVirtualMachines":
			row("virtualmachine", map[string]interface{}{"id": "storage-vm", "nic": []map[string]interface{}{{"networkid": "net", "ipaddress": "10.0.0.5"}}})
		case sharedListVolumes:
			if created != 0 {
				row("volume", map[string]interface{}{"id": "new-data", "name": "cks-pvc-data-cluster-claim", "diskofferingid": "disk", "zoneid": "zone", "size": diskSize})
			}
		case "createVolume":
			created++
			if r.FormValue("name") != "cks-pvc-data-cluster-claim" || r.FormValue("zoneid") != "zone" {
				t.Errorf("DATA creation is not scoped to the claim")
			}
		default:
			t.Errorf("reuse called unexpected Mold API %s", api)
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{strings.ToLower(api) + "response": result})
	}))
	defer server.Close()

	conn, ok := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", ClusterUUID: "cluster", VerifySSL: true}).(SharedFSConnector)
	if !ok {
		t.Fatal("the cloud connector must support SharedFS")
	}
	for range 2 {
		vol, err := conn.CreateSharedFS(context.Background(), SharedFSRequest{
			Name: "claim", ExistingSharedFSID: "fs", Protocol: SharedFSSMB, NetworkID: "net", DiskOfferingID: "disk", SizeGiB: 1,
		})
		if err != nil || vol.BackingID != "new-data" || vol.ID != "fs" || vol.Size != diskSize {
			t.Fatalf("unexpected reuse result %+v, %v", vol, err)
		}
	}
	if created != 1 {
		t.Fatalf("created %d volumes for one claim", created)
	}
}

func TestSharedFSReuseDeletesDataThroughBackingVolumeDetach(t *testing.T) {
	const dataID = "reused-backing-data"
	var attached, allowDetach, deleted atomic.Bool
	attached.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := r.FormValue("command")
		result := map[string]interface{}{}
		switch api {
		case "listVolumes":
			if id := r.FormValue("id"); id != dataID {
				t.Errorf("lookup volume = %q, want %q", id, dataID)
			}
			vm := ""
			if attached.Load() {
				vm = "storage-vm"
			}
			if deleted.Load() {
				result["count"] = 0

				break
			}
			result["volume"] = []map[string]string{{"id": dataID, "name": "pvc-owned-data", "virtualmachineid": vm}}
			result["count"] = 1
		case "detachStorageServiceBackingVolume":
			if r.FormValue("instanceid") != "instance" || r.FormValue("volumeid") != dataID {
				t.Error("detach is not scoped to the selected instance and data")
			}
			attached.Store(!allowDetach.Load())
			result["success"] = true
		case "deleteVolume":
			if attached.Load() || r.FormValue("id") != dataID {
				t.Error("attempted to delete DATA outside the detached volume")
			}
			deleted.Store(true)
			result["success"] = true
		default:
			t.Errorf("unexpected Mold API %s", api)
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{strings.ToLower(api) + "response": result})
	}))
	defer server.Close()

	conn, ok := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", VerifySSL: true}).(*client)
	if !ok {
		t.Fatal("the cloud connector must support SharedFS")
	}
	instance := sharedReply{"id": json.RawMessage(`"instance"`)}
	service := &sharedService{instance: instance, dataID: dataID, ownedDataName: "pvc-owned-data", fs: sharedReply{"virtualmachineid": json.RawMessage(`"storage-vm"`)}}

	if err := conn.deleteReusedSharedData(context.Background(), service); err == nil || deleted.Load() {
		t.Fatalf("expected attached DATA to be preserved, got deleted=%t, err=%v", deleted.Load(), err)
	}

	allowDetach.Store(true)
	if err := conn.deleteReusedSharedData(context.Background(), service); err != nil || !deleted.Load() {
		t.Fatalf("expected DATA deletion after detach, got deleted=%t, err=%v", deleted.Load(), err)
	}
}

func TestSharedFSNVMeCreatesHostACLWithoutCHAP(t *testing.T) {
	const host = "nqn.2014-08.org.nvmexpress:uuid:11111111-1111-4111-8111-111111111111"
	created := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api := r.FormValue("command")
		result := map[string]interface{}{}
		switch api {
		case "listStorageNvmeOfHostAcls":
			if created {
				result["count"] = 1
				result["storagenvmeofhostacl"] = []map[string]string{{"hostnqn": host}}
			}
		case "preflightStorageServiceConfiguration":
			result["configurationpreflight"] = map[string]interface{}{"status": sharedPreflightReady, "revision": 1}
		case "createStorageNvmeOfHostAcl":
			if r.FormValue("subsystemid") != "subsystem" || r.FormValue("hostnqn") != host {
				t.Error("the ACL must target the requested Host NQN and subsystem")
			}
			if r.FormValue("dhchapenabled") != "false" || r.FormValue("dhchapkey") != "" ||
				r.FormValue("dhchapctrlkey") != "" {
				t.Error("NVMe-oF Host NQN publication must work without DH-HMAC-CHAP")
			}
			created = true
		default:
			t.Errorf("NVMe-oF publication called unexpected Mold API %s", api)
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{strings.ToLower(api) + "response": result})
	}))
	defer server.Close()

	c, ok := New(&Config{APIURL: server.URL, APIKey: "fixture", SecretKey: "fixture", VerifySSL: true}).(*client)
	if !ok {
		t.Fatal("expected the Mold connector")
	}
	svc := &sharedService{protocol: SharedFSNVMeOF, instance: sharedReply{"id": json.RawMessage(`"instance"`)}}
	for range 2 {
		if err := c.grantSharedAccess(context.Background(), svc, "subsystem", host, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !created {
		t.Fatal("NVMe-oF Host NQN access was not created")
	}
}

func TestSharedStartRetryRequiresMatchingReceipt(t *testing.T) {
	name := sharedName("cluster", "claim", "nfs")
	text := func(v string) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		return b
	}
	fs := sharedReply{
		"id": text("fs"), "name": text(name), "creationrequestid": text(requestUUID(name)),
		"state": text("Error"), "creationstage": text("START_RETRY"), "backingmode": text("NEW"),
		"virtualmachineid": text("vm"), "vmstate": text("Stopped"),
	}
	if !retrySharedStart(fs, name) {
		t.Fatal("expected original stopped VM to be eligible")
	}
	for k, v := range map[string]string{
		"name": "other", "creationrequestid": "other", "creationstage": sharedStageCanceled, "backingmode": "EXISTING",
		"vmstate": "Running", "state": "Ready", "virtualmachineid": "", "id": "",
	} {
		old := fs[k]
		fs[k] = text(v)
		if retrySharedStart(fs, name) {
			t.Errorf("unexpected retry for %s", k)
		}
		fs[k] = old
	}
}

func TestLegacyNFSRequiresCanonicalMappedExport(t *testing.T) {
	svc := &sharedService{protocol: SharedFSNFS, dataID: "data"}
	text := func(v string) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}

		return b
	}
	row := sharedReply{
		"state": text(sharedReady), "pathstatus": text("LEGACY"),
		"mappingstatus": text("EXACT"), "runtimedevicepath": text("/dev/sdb"),
		"volumeuuid": text("data"), "volumemountpath": text("/srv/ablestack-storage/volumes/data"),
		"path": text("/export/pvc"), "relativepath": text("export/pvc"),
	}
	if err := verifyPublishedShare(svc, row); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"state": sharedAllocated, "pathstatus": "UNAVAILABLE", "mappingstatus": "AMBIGUOUS", "runtimedevicepath": "", "volumeuuid": "other", "volumemountpath": "/tmp", "path": "/export/other", "relativepath": "export/other"} {
		old := row[k]
		row[k] = text(v)
		if verifyPublishedShare(svc, row) == nil {
			t.Errorf("accepted mismatched %s", k)
		}
		row[k] = old
	}
	svc.protocol = SharedFSSMB
	if verifyPublishedShare(svc, row) == nil {
		t.Fatal("accepted legacy layout for SMB")
	}
}

func activationState(acl bool) (string, string) {
	if acl {
		return sharedReady, "VERIFIED"
	}

	return sharedAllocated, ""
}
