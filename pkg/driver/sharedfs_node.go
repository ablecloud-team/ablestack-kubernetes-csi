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
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/cloud"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var sharedExportPath = regexp.MustCompile(`^/[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func (ns *nodeServer) stageSharedVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if _, err := sharedReference(req.GetVolumeId()); err != nil {
		return nil, err
	}
	protocol := req.GetVolumeContext()[sharedProtocolKey]
	if !sharedCapabilities(protocol, []*csi.VolumeCapability{req.GetVolumeCapability()}) || req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid SharedFS staging parameters")
	}
	if !ns.volumeLocks.TryAcquire(req.GetVolumeId()) {
		return nil, status.Error(codes.Aborted, "SharedFS staging is in progress")
	}
	defer ns.volumeLocks.Release(req.GetVolumeId())

	pub := req.GetPublishContext()
	ip, err := netip.ParseAddr(pub["server"])
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
		return nil, status.Error(codes.InvalidArgument, "Invalid SharedFS server address")
	}
	switch protocol {
	case cloud.SharedFSNFS, cloud.SharedFSSMB:
		err = ns.stageFileShare(ctx, req, protocol)
	default:
		err = ns.stageNetworkBlock(ctx, req, protocol)
	}
	if err != nil {
		return nil, err
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// inspectSMB never unmounts a live bind or probes an unknown filesystem.
func inspectSMB(ctx context.Context, path, source string) (bool, error) {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || !filepath.IsAbs(path) || strings.ContainsAny(path, " \t\r\n\\") {
		return false, status.Error(codes.FailedPrecondition, "Cannot verify SMB mount identity")
	}
	matched := false
	for _, line := range strings.Split(string(raw), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		fields := strings.Fields(left)
		if len(fields) < 5 || fields[4] != filepath.Clean(path) {
			continue
		}
		device := strings.Fields(right)
		if !ok || matched || len(device) < 2 || device[0] != "cifs" || device[1] != source || fields[3] != "/" {
			return false, status.Error(codes.FailedPrecondition, "SMB mount source differs or is ambiguous; drain consumers and verify PVC")
		}
		matched = true
	}
	if !matched {
		return false, nil
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !filepath.IsAbs(path) {
		return false, status.Error(codes.InvalidArgument, "absolute SMB mount path required")
	}
	cmd := exec.CommandContext(probe, "stat", "-f", "--", filepath.Clean(path)) // #nosec G204 -- absolute path after end-of-options, without a shell.
	if cmd.Run() != nil {
		return true, status.Error(codes.Unavailable, "SMB mount not responding; check Mold sessions, drain consumers and recreate Pod with same PVC if needed")
	}

	return true, nil
}

func (ns *nodeServer) stageFileShare(ctx context.Context, req *csi.NodeStageVolumeRequest, protocol string) error {
	pub := req.GetPublishContext()
	if !sharedExportPath.MatchString(pub["share"]) {
		return status.Error(codes.InvalidArgument, "Invalid SharedFS share")
	}
	server, share, port := pub["server"], pub["share"], pub["port"]
	target := req.GetStagingTargetPath()
	source, filesystem, options := server+":"+share, cloud.SharedFSNFS, []string{"vers=4.1", "hard", "proto=tcp", "port=" + port}
	if protocol == cloud.SharedFSSMB {
		source, filesystem, options = "//"+server+share, "cifs", []string{"vers=3.1.1", "seal", "port=" + port}
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return status.Error(codes.InvalidArgument, "Invalid SharedFS port")
	}
	var mounted bool
	var err error
	if protocol == cloud.SharedFSSMB {
		if req.GetSecrets()["password"] == "" || pub["username"] == "" {
			return status.Error(codes.InvalidArgument, "SMB credentials missing; check node-stage-secret-name and node-stage-secret-namespace")
		}
		mounted, err = inspectSMB(ctx, target, source)
		if mounted || err != nil {
			return err
		}
	} else {
		mounted, err = ns.isMounted(ctx, target)
	}

	if mounted {
		device, _, err := ns.mounter.GetDeviceName(target)
		if err != nil || device != source {
			return status.Error(codes.FailedPrecondition, "Staging path has a different SharedFS source")
		}

		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return status.Error(codes.Internal, "Unable to inspect SharedFS staging path")
	}
	if err := ns.mounter.MakeDir(target); err != nil {
		return status.Error(codes.Internal, "Unable to create SharedFS staging path")
	}

	if protocol == cloud.SharedFSSMB {
		secrets := req.GetSecrets()
		user, password := pub["username"], secrets["password"]
		if user == "" || password == "" || strings.ContainsAny(user+password, "\r\n\x00") {
			return status.Error(codes.InvalidArgument, "A valid SMB stage secret is required")
		}
		file, cleanup, err := sharedSecretFile([]byte("username=" + user + "\npassword=" + password + "\n"))
		if err != nil {
			return status.Error(codes.Internal, "Unable to prepare SMB authentication")
		}
		defer cleanup()
		options = append(options, "credentials="+file)
	}
	if err := ns.mounter.Mount(source, target, filesystem, options); err != nil {
		if protocol == cloud.SharedFSSMB && (errors.Is(err, os.ErrPermission) || strings.Contains(strings.ToLower(err.Error()), "permission denied")) {
			return status.Error(codes.PermissionDenied, "SMB access denied; verify the PV stage Secret and Mold client ACL before retry")
		}

		return status.Errorf(codes.Unavailable, "%s mount failed for SharedFS %s", protocol, req.GetVolumeId())
	}

	return nil
}

func sharedSecretFile(contents []byte) (string, func(), error) {
	file, err := os.CreateTemp("/dev/shm", "mold-csi-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	_, writeErr := file.Write(contents)
	err = errors.Join(writeErr, file.Close())
	if err != nil {
		cleanup()

		return "", nil, err
	}

	return file.Name(), cleanup, nil
}

type sharedSession struct {
	WWID     string `json:"wwid,omitempty"`
	Protocol string `json:"Protocol"`
	Server   string `json:"Server"`
	Target   string `json:"Target"`
	Device   string `json:"Device"`
	Port     int    `json:"Port"`
	Unit     int    `json:"Unit"`
}

func sharedSessionPath(staging string) string {
	return filepath.Clean(staging) + ".mold-sharedfs"
}

func readSharedSession(staging string) (sharedSession, error) {
	var session sharedSession
	data, err := os.ReadFile(sharedSessionPath(staging))
	if err != nil {
		return session, err
	}
	if err := json.Unmarshal(data, &session); err != nil {
		return session, err
	}

	return session, nil
}

func writeSharedSession(staging string, session sharedSession) error {
	path := sharedSessionPath(staging)
	f, err := os.CreateTemp(filepath.Dir(path), ".mold-sharedfs-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(session), f.Close()); err != nil {
		return err
	}

	return os.Rename(f.Name(), path)
}

func (ns *nodeServer) publishSharedNode(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if _, err := sharedReference(req.GetVolumeId()); err != nil {
		return nil, err
	}
	route := req.GetVolumeContext()[sharedProtocolKey]
	staging, target := req.GetStagingTargetPath(), req.GetTargetPath()
	capability := req.GetVolumeCapability()
	if !sharedCapabilities(route, []*csi.VolumeCapability{capability}) || staging == "" || target == "" {
		return nil, status.Error(codes.InvalidArgument, "Invalid SharedFS publication parameters")
	}
	var mounted bool
	var err error
	if route == cloud.SharedFSSMB {
		pub := req.GetPublishContext()
		source := "//" + pub["server"] + pub["share"]
		ok, e := inspectSMB(ctx, staging, source)
		if e != nil {
			return nil, e
		}
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "Stage the SMB share before publishing")
		}
		mounted, err = inspectSMB(ctx, target, source)
		if err != nil {
			return nil, err
		}
	} else {
		mounted, err = ns.isMounted(ctx, target)
	}

	if mounted {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, status.Error(codes.Internal, "Unable to inspect SharedFS publication path")
	}

	source := staging
	if capability.GetBlock() != nil {
		device, err := ns.prepareSharedBlockTarget(staging, target, route)
		if err != nil {
			return nil, err
		}
		source = device
	} else if err := ns.mounter.MakeDir(target); err != nil {
		return nil, status.Error(codes.Internal, "Unable to create the SharedFS publication path")
	}
	mountFlags := []string{"bind"}
	if req.GetReadonly() {
		mountFlags = append(mountFlags, "ro")
	}
	if err := ns.mounter.Mount(source, target, "", mountFlags); err != nil {
		return nil, status.Error(codes.Internal, "Unable to bind the staged SharedFS volume")
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

func (ns *nodeServer) prepareSharedBlockTarget(staging, target, protocol string) (string, error) {
	session, err := readSharedSession(staging)
	if err != nil || session.Protocol != protocol {
		return "", status.Error(codes.FailedPrecondition, "SharedFS block session is not staged")
	}
	device, err := findSharedDevice(session)
	if err != nil || !session.accepts(device, sharedWWID(device)) {
		return "", status.Error(codes.FailedPrecondition, "SharedFS staged device identity changed")
	}
	if err := ns.mounter.MakeDir(filepath.Dir(target)); err != nil {
		return "", status.Error(codes.Internal, "Unable to create the SharedFS block parent path")
	}
	if err := ns.mounter.MakeFile(target); err != nil && !os.IsExist(err) {
		return "", status.Error(codes.Internal, "Unable to create the SharedFS block publication path")
	}

	return device, nil
}

func (ns *nodeServer) unstageSharedVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if _, err := sharedReference(req.GetVolumeId()); err != nil {
		return nil, err
	}
	target := req.GetStagingTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "SharedFS staging path is required")
	}
	if !ns.volumeLocks.TryAcquire(req.GetVolumeId()) {
		return nil, status.Error(codes.Aborted, "SharedFS staging is in progress")
	}
	defer ns.volumeLocks.Release(req.GetVolumeId())

	if err := ns.mounter.Unstage(target); err != nil {
		return nil, status.Error(codes.Internal, "Unable to unmount the SharedFS staging path")
	}
	session, err := readSharedSession(target)
	if os.IsNotExist(err) {
		return &csi.NodeUnstageVolumeResponse{}, nil
	}
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "SharedFS session metadata is invalid")
	}
	var initiator string
	if session.Protocol == cloud.SharedFSISCSI {
		if vm, e := ns.connector.GetNodeInfo(ctx, ns.nodeName); e == nil && vm.ID != "" {
			initiator = "iqn.2026-01.com.ablecloud:cks." + vm.ID
		}
	}
	if err := detachSharedDevice(ctx, session, initiator); err != nil {
		return nil, status.Errorf(codes.Unavailable, "Unable to end SharedFS %s session: %.120s", session.Protocol, err.Error())
	}
	if err := os.Remove(sharedSessionPath(target)); err != nil && !os.IsNotExist(err) {
		return nil, status.Error(codes.Internal, "Unable to remove the SharedFS session record")
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

func verifySharedDeviceSession(s sharedSession) error {
	if s.Protocol != cloud.SharedFSISCSI && s.Protocol != cloud.SharedFSNVMeOF {
		return errors.New("invalid SharedFS block protocol")
	}
	ip, err := netip.ParseAddr(s.Server)
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		!sharedTargetName.MatchString(s.Target) || s.Port < 1 || s.Port > 65535 || s.Unit < 0 {
		return errors.New("invalid SharedFS block session")
	}

	return nil
}
