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
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/cloud"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	nvmeNamespaceName  = regexp.MustCompile(`^nvme[0-9]+n[0-9]+$`)
	nvmeControllerName = regexp.MustCompile(`^nvme[0-9]+$`)
	sharedTargetName   = regexp.MustCompile(`^(iqn|nqn)\.[a-z0-9][a-z0-9.:-]{8,220}$`)
	sharedAuthValue    = regexp.MustCompile(`^[A-Za-z0-9_+/:=-]{1,192}$`)
	iscsiControl       sync.Mutex
)

func (s sharedSession) portal() string {
	return net.JoinHostPort(s.Server, strconv.Itoa(s.Port))
}

func (ns *nodeServer) stageNetworkBlock(ctx context.Context, req *csi.NodeStageVolumeRequest, protocol string) error {
	pub := req.GetPublishContext()
	port, portErr := strconv.Atoi(pub["port"])
	unit, unitErr := strconv.Atoi(pub["unit"])
	if portErr != nil || unitErr != nil || port < 1 || port > 65535 || unit < 0 ||
		!sharedTargetName.MatchString(pub["target"]) || !sharedTargetName.MatchString(pub["initiator"]) {
		return status.Error(codes.InvalidArgument, "Invalid SharedFS block endpoint")
	}
	session := sharedSession{Protocol: protocol, Server: pub["server"], Target: pub["target"], Port: port, Unit: unit}
	target := req.GetStagingTargetPath()
	previous, err := readSharedSession(target)
	if err == nil {
		if previous.Protocol != session.Protocol || previous.Server != session.Server || previous.Target != session.Target ||
			previous.Port != session.Port || previous.Unit != session.Unit {
			return status.Error(codes.FailedPrecondition, "SharedFS block endpoint changed after staging")
		}
		session.Device = previous.Device
		session.WWID = previous.WWID
	} else if !os.IsNotExist(err) {
		return status.Error(codes.FailedPrecondition, "SharedFS session record is invalid")
	}
	device, err := findSharedDevice(session)
	if err != nil {
		if !os.IsNotExist(err) {
			return status.Error(codes.FailedPrecondition, "SharedFS endpoint is ambiguous or invalid")
		}
		if err := writeSharedSession(target, session); err != nil {
			return status.Error(codes.Internal, "Unable to record SharedFS session intent")
		}
		if err := connectSharedDevice(ctx, session, pub["initiator"], pub["node-id"], req.GetSecrets()); err != nil {
			return err
		}
		device, err = waitForSharedDevice(ctx, session)
		if err != nil {
			return status.Error(codes.Unavailable, "SharedFS target device is not available")
		}
	}
	wwid := sharedWWID(device)
	if !session.accepts(device, wwid) {
		return status.Error(codes.FailedPrecondition, "SharedFS staged device changed")
	}
	session.WWID = wwid
	session.Device = device
	if err := writeSharedSession(target, session); err != nil {
		return status.Error(codes.Internal, "Unable to persist SharedFS device identity")
	}
	if req.GetVolumeCapability().GetBlock() != nil {
		return nil
	}

	return ns.mountSharedBlock(ctx, req, target, device)
}

func (ns *nodeServer) mountSharedBlock(ctx context.Context, req *csi.NodeStageVolumeRequest, target, device string) error {
	mounted, err := ns.isMounted(ctx, target)
	if mounted {
		source, _, err := ns.mounter.GetDeviceName(target)
		if err != nil || source != device {
			return status.Error(codes.FailedPrecondition, "Staging path is mounted to a different device")
		}

		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return status.Error(codes.Internal, "Unable to inspect SharedFS staging path")
	}
	filesystem := req.GetVolumeCapability().GetMount().GetFsType()
	if filesystem == "" {
		filesystem = defaultFsType
	}
	if _, valid := ValidFSTypes[filesystem]; !valid {
		return status.Error(codes.InvalidArgument, "Unsupported filesystem for SharedFS block volume")
	}
	if err := ns.mounter.MakeDir(target); err != nil {
		return status.Error(codes.Internal, "Unable to create SharedFS staging path")
	}
	ref, err := sharedReference(req.GetVolumeId())
	if err != nil {
		return err
	}
	if ref.Mode == cloud.SharedFSExisting {
		if err := ns.mounter.Mount(device, target, filesystem, req.GetVolumeCapability().GetMount().GetMountFlags()); err != nil {
			return status.Error(codes.Unavailable, "Unable to mount the existing SharedFS block filesystem")
		}

		return nil
	}
	if err := ns.mounter.FormatAndMount(device, target, filesystem, req.GetVolumeCapability().GetMount().GetMountFlags()); err != nil {
		return status.Error(codes.Internal, "Unable to mount the SharedFS block device")
	}

	return nil
}

func waitForSharedDevice(ctx context.Context, session sharedSession) (string, error) {
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if dev, err := findSharedDevice(session); err == nil {
			return dev, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline.C:
			return "", os.ErrNotExist
		case <-ticker.C:
		}
	}
}

// Only persistent SCSI designators or NVMe namespace identifiers are portable.
// A serial-derived "nvme.*" fallback cannot authorize a path change.
func sharedWWID(device string) string {
	base := filepath.Join("/sys/class/block", filepath.Base(device))
	for _, name := range []string{"wwid", "device/wwid"} {
		value := strings.ToLower(readTrimmed(filepath.Join(base, name)))
		if strings.HasPrefix(value, "naa.") || strings.HasPrefix(value, "eui.") || strings.HasPrefix(value, "uuid.") {
			_, suffix, _ := strings.Cut(value, ".")
			if strings.Trim(suffix, "0-") != "" {
				return value
			}
		}
	}

	return ""
}

func (s sharedSession) accepts(device, wwid string) bool {
	if s.WWID != "" {
		return wwid == s.WWID
	}

	return s.Device == "" || s.Device == device
}

func findSharedDevice(s sharedSession) (string, error) {
	if err := verifySharedDeviceSession(s); err != nil {
		return "", err
	}
	if s.Protocol == cloud.SharedFSISCSI {
		dev, err := filepath.EvalSymlinks("/dev/disk/by-path/ip-" + s.portal() + "-iscsi-" + s.Target + "-lun-" + strconv.Itoa(s.Unit))
		if err == nil && strings.HasPrefix(dev, "/dev/") && blockDevice(dev) {
			return dev, nil
		}

		return "", os.ErrNotExist
	}
	var selected string
	devices, _ := filepath.Glob("/sys/class/block/nvme*n*")
	for _, path := range devices {
		name := filepath.Base(path)
		if !nvmeNamespaceName.MatchString(name) || readTrimmed(filepath.Join(path, "nsid")) != strconv.Itoa(s.Unit) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || !matchesNVMeEndpoint(filepath.Dir(resolved), s) {
			continue
		}
		device := "/dev/" + name
		if blockDevice(device) {
			if selected != "" {
				return "", errors.New("ambiguous SharedFS NVMe namespace")
			}
			selected = device
		}
	}

	if selected != "" {
		return selected, nil
	}

	return "", os.ErrNotExist
}

// A namespace is under the controller with multipathing disabled and under a
// virtual subsystem when the kernel's native NVMe multipathing is enabled.
func matchesNVMeEndpoint(parent string, session sharedSession) bool {
	if readTrimmed(filepath.Join(parent, "subsysnqn")) != session.Target {
		return false
	}
	if matchesNVMeAddress(parent, session) {
		return true
	}
	children, err := os.ReadDir(parent)
	if err != nil {
		return false
	}
	for _, child := range children {
		if nvmeControllerName.MatchString(child.Name()) && matchesNVMeAddress(filepath.Join(parent, child.Name()), session) {
			return true
		}
	}

	return false
}

func matchesNVMeAddress(controller string, session sharedSession) bool {
	wantPort := strconv.Itoa(session.Port)
	var address, port string
	fields := strings.FieldsFunc(readTrimmed(filepath.Join(controller, "address")), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	for _, field := range fields {
		k, v, _ := strings.Cut(field, "=")
		switch k {
		case "traddr":
			address = v
		case "trsvcid":
			port = v
		}
	}

	return address == session.Server && port == wantPort
}

func blockDevice(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0
}

func readTrimmed(path string) string {
	data, _ := os.ReadFile(path)

	return strings.TrimSpace(string(data))
}

func connectSharedDevice(ctx context.Context, s sharedSession, initiator, nodeID string, secrets map[string]string) error {
	switch s.Protocol {
	case cloud.SharedFSISCSI:
		return connectSharedISCSI(ctx, s, initiator, secrets)
	case cloud.SharedFSNVMeOF:
		return connectSharedNVMe(ctx, s, initiator, nodeID)
	default:
		return status.Error(codes.InvalidArgument, "Invalid SharedFS block protocol")
	}
}

func ensureInitiatorInterface(ctx context.Context, initiator string) error {
	const iface = "mold-sharedfs"
	if exec.CommandContext(ctx, "iscsiadm", "-m", "iface", "-I", iface).Run() != nil {
		if exec.CommandContext(ctx, "iscsiadm", "-m", "iface", "-I", iface, "--op", "new").Run() != nil {
			return status.Error(codes.Unavailable, "Unable to create the SharedFS iSCSI initiator interface")
		}
	}
	if exec.CommandContext(ctx, "iscsiadm", "-m", "iface", "-I", iface, "--op", "update",
		"-n", "iface.initiatorname", "-v", initiator).Run() != nil {
		return status.Error(codes.Unavailable, "Unable to set the SharedFS iSCSI initiator identity")
	}

	return nil
}

func connectSharedISCSI(ctx context.Context, s sharedSession, initiator string, secrets map[string]string) error {
	user, password := secrets["username"], secrets["password"]
	if user == "" || password == "" {
		return status.Error(codes.InvalidArgument, "Missing CHAP credentials; verify node-stage-secret-name and node-stage-secret-namespace")
	}
	if !sharedAuthValue.MatchString(user) || !sharedAuthValue.MatchString(password) {
		return status.Error(codes.InvalidArgument, "A valid iSCSI CHAP stage secret is required")
	}
	iscsiControl.Lock()
	defer iscsiControl.Unlock()

	const (
		iface           = "mold-sharedfs"
		config          = "/etc/iscsi/iscsid.conf"
		initiatorConfig = "/etc/iscsi/initiatorname.iscsi"
	)
	if err := os.WriteFile(initiatorConfig, []byte("InitiatorName="+initiator+"\n"), 0o600); err != nil {
		return status.Error(codes.Internal, "Unable to prepare the SharedFS iSCSI initiator")
	}
	if _, err := os.Stat(config); os.IsNotExist(err) {
		if err := atomicSharedFile(config, nil); err != nil {
			return status.Error(codes.Internal, "Unable to initialize the SharedFS iSCSI configuration")
		}
	}
	_ = exec.CommandContext(ctx, "iscsid", "-c", config, "-i", initiatorConfig).Run()
	if err := ensureInitiatorInterface(ctx, initiator); err != nil {
		return err
	}
	args := []string{"-m", "node", "-I", iface, "-T", s.Target, "-p", s.portal()}
	if exec.CommandContext(ctx, "iscsiadm", args...).Run() != nil {
		// iscsiadm reads node defaults using the daemon's configuration path.
		// The driver owns this container file and keeps node records on tmpfs.
		original, err := os.ReadFile(config)
		if err != nil {
			return status.Error(codes.Internal, "Unable to read the iSCSI default configuration")
		}
		chap := []byte("node.session.auth.authmethod = CHAP\n" +
			"node.session.auth.username = " + user + "\nnode.session.auth.password = " + password + "\n")
		if err := atomicSharedFile(config, chap); err != nil {
			return status.Error(codes.Internal, "Unable to prepare iSCSI CHAP")
		}
		createErr := exec.CommandContext(ctx, "iscsiadm", append(append([]string{}, args...), "--op", "new")...).Run() // #nosec G204 -- port, address and target name are validated before invocation.
		if err := atomicSharedFile(config, original); err != nil {
			_ = os.Remove(config)

			return status.Error(codes.Internal, "Unable to restore the iSCSI default configuration")
		}
		if createErr != nil {
			return status.Error(codes.Unavailable, "Unable to create the SharedFS iSCSI node record")
		}
	}
	// #nosec G204 -- port, address and target name are validated before invocation.
	if loginErr := exec.CommandContext(ctx, "iscsiadm", append(args, "--login")...).Run(); loginErr != nil {
		var exit *exec.ExitError
		if errors.As(loginErr, &exit) && exit.ExitCode() == 24 {
			return status.Error(codes.PermissionDenied, "iSCSI login rejected; check CHAP stage Secret and initiator ACL")
		}

		return status.Error(codes.Unavailable, "SharedFS iSCSI login failed")
	}

	return nil
}

func atomicSharedFile(path string, content []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".sharedfs-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}

	return os.Rename(file.Name(), path)
}

func connectSharedNVMe(ctx context.Context, s sharedSession, initiator, nodeID string) error {
	// The controller authorizes a CKS Host NQN at the target. These flags do
	// not depend on kernel DH-HMAC-CHAP support or a per-PV Secret.
	// #nosec G204 -- Stage already validated the address, port and NQNs.
	if exec.CommandContext(ctx, "nvme", "connect", "--transport=tcp", "--traddr="+s.Server,
		"--trsvcid="+strconv.Itoa(s.Port), "--nqn="+s.Target, "--hostnqn="+initiator, "--hostid="+nodeID).Run() != nil {
		return status.Error(codes.Unavailable, "SharedFS NVMe/TCP connection failed")
	}

	return nil
}

func ensureSingleNamespace(s sharedSession, device string) error {
	paths, err := filepath.Glob("/sys/class/block/nvme*n*")
	if err != nil {
		return err
	}
	for _, path := range paths {
		if !nvmeNamespaceName.MatchString(filepath.Base(path)) {
			continue
		}
		parent, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if readTrimmed(filepath.Join(filepath.Dir(parent), "subsysnqn")) == s.Target && "/dev/"+filepath.Base(path) != device {
			return errors.New("NVMe subsystem has additional namespaces")
		}
	}

	return nil
}

// Never log out an entire target when another LUN, namespace or mount still uses it.
func ensureSharedDetachSafe(s sharedSession) error {
	device, err := findSharedDevice(s)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if s.Protocol == cloud.SharedFSISCSI {
		paths, err := filepath.Glob("/dev/disk/by-path/ip-" + s.portal() + "-iscsi-" + s.Target + "-lun-*")
		if err != nil || len(paths) > 1 || (len(paths) > 0 && device == "") {
			return errors.New("iSCSI session is shared or ambiguous")
		}
	} else if err := ensureSingleNamespace(s, device); err != nil {
		return err
	}
	if device == "" {
		return nil
	}
	if !s.accepts(device, sharedWWID(device)) {
		return errors.New("SharedFS device identity changed before logout")
	}
	base := filepath.Join("/sys/class/block", filepath.Base(device))
	holders, err := os.ReadDir(filepath.Join(base, "holders"))
	if err != nil || len(holders) > 0 {
		return errors.New("SharedFS device holders not cleared")
	}
	dev := readTrimmed(filepath.Join(base, "dev"))
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if dev == "" || err != nil {
		return errors.New("SharedFS device mount state unavailable")
	}
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 2 && fields[2] == dev {
			return errors.New("SharedFS device is mounted")
		}
	}

	return nil
}

// The node Pod owns an in-memory discovery database. A replacement Pod may
// inherit kernel sessions but no userspace records. Never log out by portal.
func kernelSession(s sharedSession) (string, error) {
	entries, err := os.ReadDir("/sys/class/iscsi_session")
	if err != nil {
		return "", errors.New("cannot inspect iSCSI sessions")
	}
	var found string
	for _, entry := range entries {
		name := entry.Name()
		sid := strings.TrimPrefix(name, "session")
		if _, err := strconv.ParseUint(sid, 10, 32); err != nil || name == sid {
			continue
		}
		path := filepath.Join("/sys/class/iscsi_session", name)
		if readTrimmed(filepath.Join(path, "targetname")) != s.Target {
			continue
		}
		conns, err := filepath.Glob("/sys/class/iscsi_connection/connection" + sid + ":*")
		if err != nil || len(conns) != 1 {
			return "", errors.New("ambiguous iSCSI connection")
		}
		if readTrimmed(filepath.Join(conns[0], "persistent_address")) != s.Server || readTrimmed(filepath.Join(conns[0], "persistent_port")) != strconv.Itoa(s.Port) {
			return "", errors.New("iSCSI portal changed")
		}
		if found != "" {
			return "", errors.New("multiple matching iSCSI sessions")
		}
		found = sid
	}

	return found, nil
}

func recoverISCSIControl(ctx context.Context, s sharedSession, initiator string) error {
	sid, err := kernelSession(s)
	if err != nil || sid == "" {
		return err
	}
	if !sharedTargetName.MatchString(initiator) || !strings.HasPrefix(initiator, "iqn.2026-01.com.ablecloud:cks.") {
		return errors.New("cannot verify local iSCSI initiator")
	}
	sessionDir := "/sys/class/iscsi_session/session" + sid
	if actual := readTrimmed(sessionDir + "/initiatorname"); actual != "" && actual != initiator {
		return errors.New("local initiator differs")
	}
	device, err := findSharedDevice(s)
	if err != nil {
		return errors.New("cannot verify session device")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/class/block", filepath.Base(device)))
	if err != nil || !strings.Contains(resolved, "/session"+sid+"/") {
		return errors.New("session and LUN disagree")
	}
	units, _ := filepath.Glob(sessionDir + "/device/target*/*:*:*:*/block/*")
	if len(units) != 1 || filepath.Base(units[0]) != filepath.Base(device) {
		return errors.New("iSCSI session has unverified units")
	}
	const config = "/etc/iscsi/iscsid.conf"
	const identity = "/etc/iscsi/initiatorname.iscsi"
	if _, err := os.Stat(identity); os.IsNotExist(err) {
		if atomicSharedFile(identity, []byte("InitiatorName="+initiator+"\n")) != nil {
			return errors.New("cannot restore initiator")
		}
	}
	if readTrimmed(identity) != "InitiatorName="+initiator {
		return errors.New("initiator ownership mismatch")
	}
	if _, err := os.Stat(config); os.IsNotExist(err) {
		if atomicSharedFile(config, nil) != nil {
			return errors.New("cannot restore iSCSI configuration")
		}
	}
	if err := ensureInitiatorInterface(ctx, initiator); err != nil {
		return err
	}
	_ = exec.CommandContext(ctx, "iscsid", "-c", config, "-i", identity).Run()
	if current, err := kernelSession(s); err != nil || current != sid {
		return errors.New("session changed during recovery")
	}
	if err := ensureSharedDetachSafe(s); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "iscsiadm", "-m", "session", "-r", sid, "--logout").Run(); err != nil {
		return fmt.Errorf("verified session logout: %w", err)
	}

	return nil
}

func detachSharedDevice(ctx context.Context, s sharedSession, initiator string) error {
	if err := verifySharedDeviceSession(s); err != nil {
		return err
	}
	if s.Protocol == cloud.SharedFSISCSI {
		iscsiControl.Lock()
		defer iscsiControl.Unlock()
	}
	if err := ensureSharedDetachSafe(s); err != nil {
		return err
	}
	if s.Protocol == cloud.SharedFSISCSI {
		return detachSharedISCSI(ctx, s, initiator)
	}
	controllers, err := os.ReadDir("/sys/class/nvme")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range controllers {
		if !nvmeControllerName.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join("/sys/class/nvme", entry.Name())
		if readTrimmed(filepath.Join(path, "subsysnqn")) != s.Target || !matchesNVMeAddress(path, s) {
			continue
		}
		// Disconnect only the observed endpoint, never every controller for this NQN.
		if err := exec.CommandContext(ctx, "nvme", "disconnect", "-d", "/dev/"+entry.Name()).Run(); err != nil {
			return err
		} // #nosec G204 -- validated kernel controller name.
	}

	return nil
}

func detachSharedISCSI(ctx context.Context, s sharedSession, initiator string) error {
	args := []string{"-m", "node", "-I", "mold-sharedfs", "-T", s.Target, "-p", s.portal()}
	if exec.CommandContext(ctx, "iscsiadm", args...).Run() != nil {
		if err := recoverISCSIControl(ctx, s, initiator); err != nil {
			return err
		}
		if sid, err := kernelSession(s); err != nil || sid != "" {
			return errors.New("waiting for session removal")
		}

		return nil
	}
	logoutErr := exec.CommandContext(ctx, "iscsiadm", append(append([]string{}, args...), "--logout")...).Run() // #nosec G204 -- port, address and target name are validated before invocation.
	var exitErr *exec.ExitError
	if logoutErr != nil && (!errors.As(logoutErr, &exitErr) || exitErr.ExitCode() != 21) {
		return fmt.Errorf("node logout: %w", logoutErr)
	}
	if sid, err := kernelSession(s); err != nil || sid != "" {
		return errors.New("waiting for kernel session removal")
	}
	deleteErr := exec.CommandContext(ctx, "iscsiadm", append(args, "--op", "delete")...).Run() // #nosec G204 -- port, address and target name are validated before invocation.
	if deleteErr != nil && (!errors.As(deleteErr, &exitErr) || exitErr.ExitCode() != 21) {
		return fmt.Errorf("node record cleanup: %w", deleteErr)
	}

	return nil
}
