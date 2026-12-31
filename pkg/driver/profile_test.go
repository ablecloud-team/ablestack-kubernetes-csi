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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPublishedCsiProfileMatchesFilesAndHostDeviceIdentity(t *testing.T) {
	root := filepath.Join("..", "..", "deploy", "profiles", "mold-gfs2-amd64")
	raw, err := os.ReadFile(filepath.Join(root, "profile.json"))
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		DriverImage string            `json:"driverImage"`
		Files       map[string]string `json:"files"`
		Images      map[string]string `json:"images"`
	}
	if err = json.Unmarshal(raw, &profile); err != nil {
		t.Fatal(err)
	}
	if len(profile.Images) != 8 {
		t.Fatalf("expected 8 locked CSI images, got %d", len(profile.Images))
	}
	for name, digest := range profile.Files {
		b, e := os.ReadFile(filepath.Join(root, name))
		if e != nil {
			t.Fatal(e)
		}
		h := sha256.Sum256(b)
		if hex.EncodeToString(h[:]) != digest {
			t.Fatalf("profile checksum mismatch: %s", name)
		}
	}
	raw, err = os.ReadFile(filepath.Join(root, "manifest.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	foundNode := false
	for {
		var d struct {
			Kind string    `yaml:"kind"`
			Spec yaml.Node `yaml:"spec"`
		}
		err = dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch d.Kind {
		case "Secret":
			t.Fatal("published profile must not contain a credential Secret")
		case "ServiceAccount":
			if d.Spec.Kind != 0 {
				t.Fatal("invalid ServiceAccount spec")
			}
		case "DaemonSet", "Deployment":
			if checkProfileWorkload(t, d.Spec, profile.DriverImage) {
				foundNode = true
			}
		}
	}
	if !foundNode {
		t.Fatal("node driver missing")
	}
}

type profilePod struct {
	Containers []struct {
		Name         string
		Image        string
		Ports        []struct{ Name string }
		VolumeMounts []struct {
			Name      string
			MountPath string `yaml:"mountPath"`
			ReadOnly  bool   `yaml:"readOnly"`
		} `yaml:"volumeMounts"`
	}
	Volumes []struct {
		Name     string
		HostPath struct{ Path string } `yaml:"hostPath"`
	}
}

func checkProfileWorkload(t *testing.T, spec yaml.Node, image string) bool {
	t.Helper()
	var workload struct{ Template struct{ Spec profilePod } }
	if err := spec.Decode(&workload); err != nil {
		t.Fatal(err)
	}
	pod := workload.Template.Spec
	if len(pod.Containers) == 0 {
		t.Fatal("missing workload containers")
	}
	ports := map[string]bool{}
	found := false
	for _, c := range pod.Containers {
		if !strings.Contains(c.Image, "@sha256:") {
			t.Fatalf("mutable image: %s", c.Image)
		}
		for _, port := range c.Ports {
			if port.Name == "" || len(port.Name) > 15 || ports[port.Name] {
				t.Fatalf("invalid or duplicate port name: %s", port.Name)
			}
			ports[port.Name] = true
		}
		if c.Name != "cloudstack-csi-node" {
			continue
		}
		if c.Image != image {
			t.Fatal("driver image mismatch")
		}
		found = true
		readonly := false
		for _, m := range c.VolumeMounts {
			if m.Name == "udev-dir" && m.MountPath == "/run/udev" && m.ReadOnly {
				readonly = true
			}
		}
		if !readonly {
			t.Fatal("serial validation requires the host udev database read-only")
		}
	}
	if found {
		for _, v := range pod.Volumes {
			if v.Name == "udev-dir" && v.HostPath.Path == "/run/udev" {
				return true
			}
		}
		t.Fatal("host udev volume missing")
	}

	return false
}
