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

import "context"

const (
	SharedFSNFS      = "nfs"
	SharedFSSMB      = "smb"
	SharedFSISCSI    = "iscsi"
	SharedFSNVMeOF   = "nvmeof"
	SharedFSExisting = "sharedfs-existing"
	SharedFSReuse    = "sharedfs-reuse"
	SharedFSNew      = "sharedfs"

	sharedReady       = "Ready"
	sharedListVolumes = "listVolumes"
	sharedReadWrite   = "READ_WRITE"
)

type SharedFSRequest struct {
	Name, Protocol, NetworkID, ServiceOfferingID, DiskOfferingID, StorageID, ProjectID string
	RootDiskGiB                                                                        int64
	ExistingSharedFSID                                                                 string
	SizeGiB                                                                            int64
	AllowedZones                                                                       []string
}

type SharedFSVolume struct {
	BackingID string
	ID        string
	Protocol  string
	Size      int64
	ZoneID    string
}

type SharedFSReference struct {
	ID, BackingID, PVCID, Protocol string
	Mode                           string
}

type SharedFSPublish struct {
	Server, Share, Target, DeviceID, Initiator, Username string
	Port                                                 int
	Unit                                                 int
}

// SharedFSConnector adds the file and network-block lifecycle to the existing disk connector.
type SharedFSConnector interface {
	CreateSharedFS(context.Context, SharedFSRequest) (*SharedFSVolume, error)
	PublishSharedFS(context.Context, SharedFSReference, string, map[string]string) (*SharedFSPublish, error)
	UnpublishSharedFS(context.Context, SharedFSReference, string) error
	DeleteSharedFS(context.Context, SharedFSReference) error
}
