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
	"encoding/json"
	"errors"
	"strings"

	"github.com/ablecloud-team/ablestack-mold-go/v2/cloudstack"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

func (c *client) GetSnapshotByID(ctx context.Context, snapshotID string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetSnapshotByID", "params", map[string]string{
		"id": snapshotID,
	})

	// Reuse Mold's restore contract. The generated SDK does not yet expose
	// snapshotcontext, so use its signed custom request for this lookup.
	type snapshotRequester interface {
		CustomRequest(string, *cloudstack.CustomServiceParams, interface{}) error
	}
	requester, ok := c.Custom.(snapshotRequester)
	if !ok {
		return nil, errors.New("custom snapshot request is unavailable")
	}
	p := &cloudstack.CustomServiceParams{}
	p.SetParam("id", snapshotID)
	p.SetParam("includesnapshotcontext", true)
	if c.projectID != "" {
		p.SetParam("projectid", c.projectID)
	}
	var result struct {
		Snapshots []json.RawMessage `json:"snapshot"`
	}
	if err := requester.CustomRequest("listSnapshots", p, &result); err != nil {
		return nil, storageAPIError(err)
	}
	if len(result.Snapshots) == 0 {
		return nil, ErrNotFound
	}
	if len(result.Snapshots) != 1 {
		return nil, ErrAlreadyExists
	}

	var snapshot cloudstack.Snapshot
	if err := json.Unmarshal(result.Snapshots[0], &snapshot); err != nil {
		return nil, err
	}
	var context struct {
		SnapshotContext struct {
			Restore struct {
				Available      bool   `json:"available"`
				DiskOfferingID string `json:"diskofferingid"`
				Size           int64  `json:"size"`
			} `json:"restore"`
		} `json:"snapshotcontext"`
	}
	if err := json.Unmarshal(result.Snapshots[0], &context); err != nil {
		return nil, err
	}
	receipt := &Snapshot{
		ID: snapshot.Id, Name: snapshot.Name, Size: snapshot.Virtualsize,
		DomainID: snapshot.Domainid, ProjectID: snapshot.Projectid, ZoneID: snapshot.Zoneid,
		VolumeID: snapshot.Volumeid, CreatedAt: snapshot.Created, State: snapshot.State,
	}
	restore := context.SnapshotContext.Restore
	if restore.Available && restore.Size == receipt.Size {
		receipt.DiskOfferingID = restore.DiskOfferingID
	}

	return receipt, nil
}

func (c *client) CreateSnapshot(ctx context.Context, volumeID, name string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	p := c.Snapshot.NewCreateSnapshotParams(volumeID)
	p.SetName(name)
	logger.V(2).Info("CloudStack API call", "command", "CreateSnapshot", "params", map[string]string{
		"volumeid": volumeID,
		"name":     name,
	})

	snapshot, err := c.Snapshot.CreateSnapshot(p)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Error %v", storageAPIError(err))
	}

	return &Snapshot{
		ID:        snapshot.Id,
		Name:      snapshot.Name,
		Size:      snapshot.Virtualsize,
		DomainID:  snapshot.Domainid,
		ProjectID: snapshot.Projectid,
		ZoneID:    snapshot.Zoneid,
		VolumeID:  snapshot.Volumeid,
		CreatedAt: snapshot.Created,
		State:     snapshot.State,
	}, nil
}

func (c *client) DeleteSnapshot(_ context.Context, snapshotID string) error {
	p := c.Snapshot.NewDeleteSnapshotParams(snapshotID)
	_, err := c.Snapshot.DeleteSnapshot(p)
	if err != nil && strings.Contains(err.Error(), "4350") {
		// CloudStack error InvalidParameterValueException
		return ErrNotFound
	}

	return storageAPIError(err)
}

func (c *client) GetSnapshotByName(ctx context.Context, name string) (*Snapshot, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetSnapshotByName", "params", map[string]string{
		"name": name,
	})
	p := c.Snapshot.NewListSnapshotsParams()
	p.SetName(name)
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	result, err := c.Snapshot.ListSnapshots(p)
	if err != nil {
		return nil, storageAPIError(err)
	}
	if len(result.Snapshots) == 0 {
		return nil, ErrNotFound
	}
	if len(result.Snapshots) != 1 {
		return nil, ErrAlreadyExists
	}
	snapshot := result.Snapshots[0]

	return &Snapshot{
		ID:        snapshot.Id,
		Name:      snapshot.Name,
		Size:      snapshot.Virtualsize,
		DomainID:  snapshot.Domainid,
		ProjectID: snapshot.Projectid,
		ZoneID:    snapshot.Zoneid,
		VolumeID:  snapshot.Volumeid,
		CreatedAt: snapshot.Created,
		State:     snapshot.State,
	}, nil
}

func (c *client) ListSnapshots(ctx context.Context, volumeID, snapshotID string) ([]*Snapshot, error) {
	logger := klog.FromContext(ctx)
	p := c.Snapshot.NewListSnapshotsParams()
	// snapshotID is optional: csi.ListSnapshotsRequest
	if snapshotID != "" {
		p.SetId(snapshotID)
	}
	// volumeID is optional: csi.ListSnapshotsRequest
	if volumeID != "" {
		p.SetVolumeid(volumeID)
	}

	// There is no list function that uses the client default project id option
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}

	logger.V(2).Info("CloudStack API call", "command", "ListSnapshots", "params", map[string]string{
		"id":       snapshotID,
		"volumeid": volumeID,
	})
	l, err := c.Snapshot.ListSnapshots(p)
	if err != nil {
		return nil, storageAPIError(err)
	}
	if l.Count == 0 {
		return []*Snapshot{}, nil
	}
	result := make([]*Snapshot, 0, l.Count)
	for _, snapshot := range l.Snapshots {
		s := &Snapshot{
			ID:        snapshot.Id,
			Name:      snapshot.Name,
			Size:      snapshot.Virtualsize,
			DomainID:  snapshot.Domainid,
			ProjectID: snapshot.Projectid,
			ZoneID:    snapshot.Zoneid,
			VolumeID:  snapshot.Volumeid,
			CreatedAt: snapshot.Created,
			State:     snapshot.State,
		}
		result = append(result, s)
	}

	return result, nil
}
