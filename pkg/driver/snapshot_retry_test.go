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
	"testing"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/cloud"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type existingVolumeConnector struct {
	cloud.Interface
	volume *cloud.Volume
}

func (c existingVolumeConnector) GetVolumeByName(context.Context, string) (*cloud.Volume, error) {
	return c.volume, nil
}

func TestRestoreRetryChecksStateAndContentSource(t *testing.T) {
	for _, tc := range []struct {
		name, state, source string
		want                codes.Code
	}{
		{"complete", "Ready", "snapshot-1", codes.OK},
		{"failed", "Destroy", "snapshot-1", codes.FailedPrecondition},
		{"partial", "Creating", "snapshot-1", codes.FailedPrecondition},
		{"unproven", "Ready", "", codes.AlreadyExists},
		{"different", "Ready", "snapshot-2", codes.AlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := NewControllerServer(existingVolumeConnector{volume: &cloud.Volume{ID: "volume-1", Name: "pvc-1", Size: 4294967296, State: tc.state, SnapshotID: tc.source, DiskOfferingID: "gfs2", ZoneID: "zone-1"}})
			src := &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snapshot-1"}}}
			req := &csi.CreateVolumeRequest{Name: "pvc-1", Parameters: map[string]string{DiskOfferingKey: "gfs2"}, VolumeContentSource: src, VolumeCapabilities: []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}}}}
			response, err := cs.CreateVolume(context.Background(), req)
			if status.Code(err) != tc.want {
				t.Fatalf("want %v got %v", tc.want, err)
			}
			if tc.want == codes.OK && (response.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId() != "snapshot-1" || response.GetVolume().GetCapacityBytes() != 4294967296) {
				t.Fatal("successful retry lost content source or size")
			}
		})
	}
}

type restoreConnector struct {
	cloud.Interface
	snapshot  cloud.Snapshot
	volume    *cloud.Volume
	createErr error
	creates   int
}

func (c *restoreConnector) GetVolumeByName(context.Context, string) (*cloud.Volume, error) {
	if c.volume != nil {
		return c.volume, nil
	}

	return nil, cloud.ErrNotFound
}

func (c *restoreConnector) GetSnapshotByID(context.Context, string) (*cloud.Snapshot, error) {
	return &c.snapshot, nil
}

func (c *restoreConnector) CreateVolumeFromSnapshot(_ context.Context, zoneID, name, projectID, snapshotID string) (*cloud.Volume, error) {
	c.creates++
	c.volume = &cloud.Volume{
		ID:             "restored",
		Name:           name,
		State:          "Ready",
		ZoneID:         zoneID,
		Size:           c.snapshot.Size,
		DiskOfferingID: c.snapshot.DiskOfferingID,
		ProjectID:      projectID,
		SnapshotID:     snapshotID,
	}
	if c.createErr != nil {
		return nil, c.createErr
	}

	return c.volume, nil
}

func TestRestoreValidatesPlacementBeforeAllocationAndRecoversLostResponse(t *testing.T) {
	for _, tc := range []struct {
		name, sourceOffering, targetOffering, requiredZone string
		capacity                                           int64
		want                                               codes.Code
	}{
		{"gfs2", "gfs2", "gfs2", "source", 1 << 30, codes.OK},
		{"rbd", "rbd", "rbd", "source", 1 << 30, codes.OK},
		{"gfs2 to rbd", "gfs2", "rbd", "source", 1 << 30, codes.InvalidArgument},
		{"rbd to gfs2", "rbd", "gfs2", "source", 1 << 30, codes.InvalidArgument},
		{"wrong zone", "gfs2", "gfs2", "other", 1 << 30, codes.InvalidArgument},
		{"requires resize", "rbd", "rbd", "source", 2 << 30, codes.InvalidArgument},
		{"unknown captured offering", "", "rbd", "source", 1 << 30, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &restoreConnector{
				snapshot:  cloud.Snapshot{ID: "snap", State: "BackedUp", Size: 1 << 30, ZoneID: "source", DiskOfferingID: tc.sourceOffering},
				createErr: errors.New("response lost after backend commit"),
			}
			req := &csi.CreateVolumeRequest{
				Name: "restore", Parameters: map[string]string{DiskOfferingKey: tc.targetOffering},
				CapacityRange:             &csi.CapacityRange{RequiredBytes: tc.capacity},
				VolumeCapabilities:        []*csi.VolumeCapability{{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}}},
				VolumeContentSource:       &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snap"}}},
				AccessibilityRequirements: &csi.TopologyRequirement{Requisite: []*csi.Topology{Topology{ZoneID: tc.requiredZone}.ToCSI()}},
			}
			cs := NewControllerServer(conn)
			_, err := cs.CreateVolume(context.Background(), req)
			if tc.want != codes.OK {
				if status.Code(err) != tc.want || conn.creates != 0 {
					t.Fatalf("expected validation before allocation: creates=%d, error=%v", conn.creates, err)
				}

				return
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("lost response should be retryable: %v", err)
			}
			resp, err := NewControllerServer(conn).CreateVolume(context.Background(), req)
			if err != nil || conn.creates != 1 || resp.GetVolume().GetVolumeId() != "restored" ||
				resp.GetVolume().GetContentSource().GetSnapshot().GetSnapshotId() != "snap" {
				t.Fatalf("retry did not reuse persistent backend receipt without a tag: creates=%d, response=%v, error=%v", conn.creates, resp, err)
			}
		})
	}
}
