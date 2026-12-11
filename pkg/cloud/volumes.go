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
	"strconv"
	"strings"

	"github.com/ablecloud-team/ablestack-mold-go/v2/cloudstack"
	"k8s.io/klog/v2"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/util"
)

func mapVolume(vol *cloudstack.Volume) *Volume {
	snapshotID := vol.Snapshotid
	if snapshotID == "" {
		for _, tag := range vol.Tags {
			if tag.Key == "mold.csi.snapshot-id" {
				snapshotID = tag.Value

				break
			}
		}
	}

	return &Volume{
		ID:               vol.Id,
		Name:             vol.Name,
		State:            vol.State,
		SnapshotID:       snapshotID,
		Size:             vol.Size,
		DiskOfferingID:   vol.Diskofferingid,
		DomainID:         vol.Domainid,
		ProjectID:        vol.Projectid,
		ZoneID:           vol.Zoneid,
		VirtualMachineID: vol.Virtualmachineid,
		DeviceID:         strconv.FormatInt(vol.Deviceid, 10),
	}
}

func (c *client) GetVolumeByID(ctx context.Context, volumeID string) (*Volume, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetVolumeByID", "params", map[string]string{
		"id": volumeID,
	})

	volume, count, err := c.Volume.GetVolumeByID(volumeID)
	if err != nil {
		if count == 0 {
			return nil, ErrNotFound
		}

		return nil, storageAPIError(err)
	}

	return mapVolume(volume), nil
}

func (c *client) GetVolumeByName(ctx context.Context, name string) (*Volume, error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("CloudStack API call", "command", "GetVolumeByName", "params", map[string]string{
		"name": name,
	})

	volume, count, err := c.Volume.GetVolumeByName(name)
	if err != nil {
		if count == 0 {
			return nil, ErrNotFound
		}

		return nil, storageAPIError(err)
	}

	return mapVolume(volume), nil
}

func (c *client) CreateVolume(ctx context.Context, diskOfferingID, zoneID, name string, sizeInGB int64) (string, error) {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewCreateVolumeParams()
	p.SetDiskofferingid(diskOfferingID)
	p.SetZoneid(zoneID)
	p.SetName(name)
	p.SetSize(sizeInGB)
	// There is no create function that uses the client default project id option
	if c.projectID != "" {
		p.SetProjectid(c.projectID)
	}
	logger.V(2).Info("CloudStack API call", "command", "CreateVolume", "params", map[string]string{
		"diskofferingid": diskOfferingID,
		"zoneid":         zoneID,
		"name":           name,
		"size":           strconv.FormatInt(sizeInGB, 10),
	})
	vol, err := c.Volume.CreateVolume(p)
	if err != nil {
		return "", storageAPIError(err)
	}

	return vol.Id, nil
}

func (c *client) DeleteVolume(ctx context.Context, id string) error {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewDeleteVolumeParams(id)
	logger.V(2).Info("CloudStack API call", "command", "DeleteVolume", "params", map[string]string{
		"id": id,
	})
	_, err := c.Volume.DeleteVolume(p)
	if err != nil && strings.Contains(err.Error(), "4350") {
		// CloudStack error InvalidParameterValueException
		return ErrNotFound
	}

	return storageAPIError(err)
}

func (c *client) AttachVolume(ctx context.Context, volumeID, vmID string) (string, error) {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewAttachVolumeParams(volumeID, vmID)
	logger.V(2).Info("CloudStack API call", "command", "AttachVolume", "params", map[string]string{
		"id":               volumeID,
		"virtualmachineid": vmID,
	})
	r, err := c.Volume.AttachVolume(p)
	if err != nil {
		return "", storageAPIError(err)
	}

	return strconv.FormatInt(r.Deviceid, 10), nil
}

func (c *client) DetachVolume(ctx context.Context, volumeID string) error {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewDetachVolumeParams()
	p.SetId(volumeID)
	logger.V(2).Info("CloudStack API call", "command", "DetachVolume", "params", map[string]string{
		"id": volumeID,
	})
	_, err := c.Volume.DetachVolume(p)

	return storageAPIError(err)
}

// ExpandVolume expands the volume to new size.
func (c *client) ExpandVolume(ctx context.Context, volumeID string, newSizeInGB int64) error {
	logger := klog.FromContext(ctx)
	volume, _, err := c.Volume.GetVolumeByID(volumeID)
	if err != nil {
		return fmt.Errorf("failed to retrieve volume '%s': %w", volumeID, storageAPIError(err))
	}
	if volume.State != "Allocated" && volume.State != "Ready" {
		return fmt.Errorf("volume '%s' is not in 'Allocated' or 'Ready' state to get resized", volumeID)
	}
	currentSize := volume.Size
	if currentSize >= util.GigaBytesToBytes(newSizeInGB) {
		return nil
	}

	currentSizeInGB := util.RoundUpBytesToGB(currentSize)
	volumeName := volume.Name
	p := c.Volume.NewResizeVolumeParams(volumeID)
	p.SetId(volumeID)
	p.SetSize(newSizeInGB)
	logger.V(2).Info("CloudStack API call", "command", "ExpandVolume", "params", map[string]string{
		"name":           volumeName,
		"volumeid":       volumeID,
		"current_size":   strconv.FormatInt(currentSizeInGB, 10),
		"requested_size": strconv.FormatInt(newSizeInGB, 10),
	})
	// Execute the API call to resize the volume.
	_, err = c.Volume.ResizeVolume(p)
	if err != nil {
		// Handle the error accordingly
		return fmt.Errorf("failed to expand volume '%s': %w", volumeID, storageAPIError(err))
	}

	return nil
}

func (c *client) CreateVolumeFromSnapshot(ctx context.Context, zoneID, name, projectID, snapshotID string) (*Volume, error) {
	logger := klog.FromContext(ctx)
	p := c.Volume.NewCreateVolumeParams()
	p.SetZoneid(zoneID)
	if projectID != "" {
		p.SetProjectid(projectID)
	}
	p.SetName(name)
	p.SetSnapshotid(snapshotID)
	// Mold inherits the captured offering and size for data-disk snapshots.
	logger.V(2).Info("Creating volume from snapshot", "name", name, "snapshotID", snapshotID, "zoneID", zoneID)
	vol, err := c.Volume.CreateVolume(p)
	if err != nil {
		return nil, fmt.Errorf("failed to create volume from snapshot %q: %w", snapshotID, storageAPIError(err))
	}

	return mapVolume((*cloudstack.Volume)(vol)), nil
}
