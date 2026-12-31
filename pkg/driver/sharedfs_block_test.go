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

package driver

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNVMeNamespaceEndpointWithAndWithoutMultipath(t *testing.T) {
	session := sharedSession{Target: "nqn.2026-01.com.ablecloud:csi.fixture", Server: "10.220.6.40", Port: 4420}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, multipath := range []bool{false, true} {
		parent := t.TempDir()
		controller := parent
		if multipath {
			controller = filepath.Join(parent, "nvme1")
			if err := os.Mkdir(controller, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(parent, "subsysnqn"), session.Target)
		write(filepath.Join(controller, "address"), "traddr=10.220.6.40,trsvcid=4420,src_addr=10.220.6.99")
		if !matchesNVMeEndpoint(parent, session) {
			t.Fatalf("expected portal match with multipath=%t", multipath)
		}
		write(filepath.Join(controller, "address"), "traddr=10.220.6.41,trsvcid=4420")
		if matchesNVMeEndpoint(parent, session) {
			t.Fatalf("unexpected portal match with multipath=%t", multipath)
		}
	}
}

func TestSharedDeviceIdentity(t *testing.T) {
	s := sharedSession{Target: "iqn.2026-01.com.ablecloud:fixture-a", Unit: 0, Device: "/dev/sdc", WWID: "naa.6001405abcdef012"}
	if !s.accepts("/dev/sdd", s.WWID) || s.accepts("/dev/sdc", "naa.6001405abcdef013") || s.accepts("/dev/sdd", "") {
		t.Fatal("changed identity or missing proof")
	}
	s.WWID = ""
	if s.accepts("/dev/sdd", "naa.6001405abcdef012") {
		t.Fatal("legacy record without WWID allowed path change")
	}
}
