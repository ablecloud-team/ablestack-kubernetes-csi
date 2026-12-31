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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/cloud"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/hashicorp/go-uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	sharedBackendKey   = "csi.cloudstack.apache.org/backend"
	sharedProtocolKey  = "csi.cloudstack.apache.org/protocol"
	sharedNetworkKey   = "csi.cloudstack.apache.org/network-id"
	sharedOfferingKey  = "csi.cloudstack.apache.org/service-offering-id"
	sharedStorageKey   = "csi.cloudstack.apache.org/storage-id"
	sharedProjectKey   = "csi.cloudstack.apache.org/project-id"
	sharedRootDiskKey  = "csi.cloudstack.apache.org/sharedfs-root-disk-gib"
	sharedExistingKey  = "csi.cloudstack.apache.org/existing-sharedfs-id"
	sharedHandlePrefix = "sharedfs:"
)

func isSharedVolume(id string) bool {
	return strings.HasPrefix(id, sharedHandlePrefix) || strings.HasPrefix(id, "sharedfs-reuse:") ||
		strings.HasPrefix(id, "sharedfs-existing:")
}

func sharedReference(handle string) (cloud.SharedFSReference, error) {
	var ref cloud.SharedFSReference
	parts := strings.Split(handle, ":")
	if !isSharedVolume(handle) || len(parts) < 4 {
		return ref, status.Error(codes.InvalidArgument, "Invalid SharedFS volume handle")
	}
	ref.Mode = parts[0]
	ref.ID = parts[1]
	switch {
	case ref.Mode == "sharedfs" && len(parts) == 4:
		ref.PVCID, ref.Protocol = parts[2], parts[3]
	case ref.Mode == cloud.SharedFSReuse && len(parts) == 5:
		ref.BackingID, ref.PVCID, ref.Protocol = parts[2], parts[3], parts[4]
	case ref.Mode == cloud.SharedFSExisting && len(parts) == 4:
		ref.BackingID, ref.Protocol = parts[2], parts[3]
	default:
		return ref, status.Error(codes.InvalidArgument, "Invalid SharedFS volume handle")
	}
	for _, value := range parts[1 : len(parts)-1] {
		if _, err := uuid.ParseUUID(value); err != nil {
			return ref, status.Error(codes.InvalidArgument, "Invalid SharedFS identity")
		}
	}
	switch ref.Protocol {
	case cloud.SharedFSNFS, cloud.SharedFSSMB, cloud.SharedFSISCSI, cloud.SharedFSNVMeOF:
		return ref, nil
	default:
		return ref, status.Error(codes.InvalidArgument, "Invalid SharedFS protocol")
	}
}

func sharedCapabilities(protocol string, caps []*csi.VolumeCapability) bool {
	if len(caps) == 0 {
		return false
	}

	for _, cap := range caps {
		mode := cap.GetAccessMode().GetMode()
		switch protocol {
		case cloud.SharedFSNFS, cloud.SharedFSSMB:
			if cap.GetMount() == nil || (mode != csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER &&
				mode != csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER) {
				return false
			}
		case cloud.SharedFSISCSI, cloud.SharedFSNVMeOF:
			if (cap.GetMount() == nil && cap.GetBlock() == nil) ||
				mode != csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER {
				return false
			}
		default:
			return false
		}
	}

	return true
}

func sharedStatus(err error) error {
	if errors.Is(err, cloud.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	if errors.Is(err, cloud.ErrAlreadyExists) {
		return status.Error(codes.AlreadyExists, err.Error())
	}
	if code := status.Code(err); code != codes.Unknown {
		return err
	}

	return status.Error(codes.Unavailable, err.Error())
}

func (cs *controllerServer) createSharedVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	backend, ok := cs.connector.(cloud.SharedFSConnector)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "Mold SharedFS is unavailable")
	}
	params := req.GetParameters()
	protocol := params[sharedProtocolKey]
	if !sharedCapabilities(protocol, req.GetVolumeCapabilities()) {
		return nil, status.Error(codes.InvalidArgument, "Access mode or volume mode is incompatible with the SharedFS protocol")
	}
	if req.GetVolumeContentSource() != nil {
		return nil, status.Error(codes.Unimplemented, "SharedFS content sources require a protocol-aware restore")
	}
	if !cs.volumeLocks.TryAcquire(req.GetName()) {
		return nil, status.Error(codes.Aborted, "SharedFS provisioning is in progress")
	}
	defer cs.volumeLocks.Release(req.GetName())

	pvcID := strings.TrimPrefix(req.GetName(), "pvc-")
	if _, err := uuid.ParseUUID(pvcID); err != nil || pvcID == req.GetName() {
		return nil, status.Error(codes.InvalidArgument, "SharedFS requires the provisioner's PVC UID")
	}
	if err := validateSharedIDs(params); err != nil {
		return nil, err
	}
	size, err := determineSize(req)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	var rootGiB int64
	if raw := params[sharedRootDiskKey]; raw != "" {
		rootGiB, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || rootGiB < 5 {
			return nil, status.Error(codes.InvalidArgument, "Invalid SharedFS root disk size")
		}
	}

	var allowedZones []string
	if want := req.GetAccessibilityRequirements().GetRequisite(); len(want) != 0 {
		for _, candidate := range want {
			zone, err := NewTopology(candidate)
			if err == nil {
				allowedZones = append(allowedZones, zone.ZoneID)
			}
		}
		if len(allowedZones) == 0 {
			return nil, status.Error(codes.InvalidArgument, "No valid SharedFS topology in the request")
		}
	}
	if id := params[sharedExistingKey]; id != "" {
		release, lockErr := cs.sharedWriters.acquire(ctx, id)
		if lockErr != nil {
			return nil, lockErr
		}
		defer release()
	}
	vol, err := backend.CreateSharedFS(ctx, cloud.SharedFSRequest{
		Name: pvcID, Protocol: protocol, NetworkID: params[sharedNetworkKey], ServiceOfferingID: params[sharedOfferingKey],
		DiskOfferingID: params[DiskOfferingKey], StorageID: params[sharedStorageKey], ProjectID: params[sharedProjectKey],
		SizeGiB: size, RootDiskGiB: rootGiB, ExistingSharedFSID: params[sharedExistingKey], AllowedZones: allowedZones,
	})
	if err != nil {
		return nil, sharedStatus(err)
	}
	handle := sharedHandlePrefix + vol.ID + ":" + pvcID + ":" + protocol
	if params[sharedExistingKey] != "" {
		handle = "sharedfs-reuse:" + vol.ID + ":" + vol.BackingID + ":" + pvcID + ":" + protocol
	}
	if _, err := sharedReference(handle); err != nil || vol.Protocol != protocol || vol.Size <= 0 || vol.ZoneID == "" {
		return nil, status.Error(codes.FailedPrecondition, "Mold returned an incomplete SharedFS receipt")
	}
	topology := Topology{ZoneID: vol.ZoneID}.ToCSI()

	if _, err := sharedCredentials(ctx, handle, true); err != nil {
		return nil, err
	}

	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId: handle, CapacityBytes: vol.Size,
		VolumeContext:      map[string]string{sharedProtocolKey: protocol},
		AccessibleTopology: []*csi.Topology{topology},
	}}, nil
}

func (cs *controllerServer) publishSharedVolume(ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	ref, err := sharedReference(req.GetVolumeId())
	if err != nil {
		return nil, err
	}
	if _, err := uuid.ParseUUID(req.GetNodeId()); err != nil {
		return nil, status.Error(codes.InvalidArgument, "SharedFS requires a Mold node UUID")
	}
	if req.GetVolumeContext()[sharedProtocolKey] != ref.Protocol ||
		!sharedCapabilities(ref.Protocol, []*csi.VolumeCapability{req.GetVolumeCapability()}) {
		return nil, status.Error(codes.InvalidArgument, "Invalid SharedFS capability")
	}
	backend, ok := cs.connector.(cloud.SharedFSConnector)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "Mold SharedFS is unavailable")
	}
	release, lockErr := cs.sharedWriters.acquire(ctx, ref.ID)
	if lockErr != nil {
		return nil, lockErr
	}
	defer release()

	credentials := req.GetSecrets()
	if ref.Mode != cloud.SharedFSExisting {
		credentials, err = sharedCredentials(ctx, req.GetVolumeId(), false)
		if err != nil {
			return nil, err
		}
	}
	info, err := backend.PublishSharedFS(ctx, ref, req.GetNodeId(), credentials)
	if err != nil {
		return nil, sharedStatus(err)
	}

	return &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{
		"server": info.Server, "share": info.Share, "target": info.Target,
		"initiator": info.Initiator, "node-id": req.GetNodeId(), "port": strconv.Itoa(info.Port), "unit": strconv.Itoa(info.Unit), "device-id": info.DeviceID, "username": info.Username,
	}}, nil
}

func (cs *controllerServer) releaseSharedVolume(ctx context.Context, handle, node string, remove bool) error {
	ref, err := sharedReference(handle)
	if err != nil {
		return err
	}
	backend, ok := cs.connector.(cloud.SharedFSConnector)
	if !ok {
		return status.Error(codes.FailedPrecondition, "Mold SharedFS is unavailable")
	}
	if ref.Mode == cloud.SharedFSExisting {
		return nil
	}
	release, lockErr := cs.sharedWriters.acquire(ctx, ref.ID)
	if lockErr != nil {
		return lockErr
	}
	defer release()
	if remove {
		err = backend.DeleteSharedFS(ctx, ref)
		if err != nil {
			return sharedStatus(err)
		}

		return deleteSharedCredentials(ctx, handle)
	}
	if _, err := uuid.ParseUUID(node); err != nil {
		return status.Error(codes.InvalidArgument, "SharedFS requires a Mold node UUID")
	}
	err = backend.UnpublishSharedFS(ctx, ref, node)
	if err != nil && !errors.Is(err, cloud.ErrNotFound) {
		return sharedStatus(err)
	}

	return nil
}

// sharedWriterQueue serializes mutations of one SharedFS, including different PVCs.
// A reference covers both waiting and running RPCs. Mold arbitrates across replicas.
type sharedWriterQueue struct {
	mu      sync.Mutex
	entries map[string]*sharedWriter
}
type sharedWriter struct {
	token chan struct{}
	refs  int
}

func (q *sharedWriterQueue) acquire(ctx context.Context, id string) (func(), error) {
	id = strings.ToLower(id)
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[string]*sharedWriter)
	}
	w := q.entries[id]
	if w == nil {
		w = &sharedWriter{token: make(chan struct{}, 1)}
		q.entries[id] = w
	}
	if w.refs >= 64 {
		q.mu.Unlock()

		return nil, status.Error(codes.ResourceExhausted, "SharedFS writer queue is full")
	}
	w.refs++
	q.mu.Unlock()
	drop := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		w.refs--
		if w.refs == 0 {
			delete(q.entries, id)
		}
	}
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	select {
	case w.token <- struct{}{}:
		release := func() { <-w.token; drop() }
		if wait.Err() != nil {
			release()

			return nil, status.FromContextError(wait.Err()).Err()
		}

		return release, nil
	case <-wait.Done():
		drop()

		return nil, status.FromContextError(wait.Err()).Err()
	}
}

func validateSharedIDs(params map[string]string) error {
	required := []string{sharedNetworkKey, DiskOfferingKey}
	if params[sharedExistingKey] == "" {
		required = append(required, sharedOfferingKey)
	} else {
		required = append(required, sharedExistingKey)
	}
	for _, key := range required {
		if _, err := uuid.ParseUUID(params[key]); err != nil {
			return status.Errorf(codes.InvalidArgument, "SharedFS requires a UUID for %s", key)
		}
	}

	return nil
}
