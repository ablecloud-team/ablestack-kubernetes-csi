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
	"fmt"
	"strconv"
	"strings"
)

type protocolAPI struct {
	list, create, remove                                  string
	listACL, createACL, removeACL, aclRef, principalField string
	port                                                  int
}

var protocols = map[string]protocolAPI{
	SharedFSNFS: {
		"listStorageNfsExports", "createStorageNfsExport", "deleteStorageNfsExport",
		"listStorageNfsAcls", "createStorageNfsAcl", "deleteStorageNfsAcl", "exportid", "principal", 2049,
	},
	SharedFSSMB: {
		"listStorageSmbShares", "createStorageSmbShare", "deleteStorageSmbShare",
		"", "", "", "", "", 445,
	},
	SharedFSISCSI: {
		"listStorageIscsiTargets", "createStorageIscsiTarget", "deleteStorageIscsiTarget",
		"listStorageIscsiAcls", "createStorageIscsiAcl", "deleteStorageIscsiAcl", "targetid", "initiatoriqn", 3260,
	},
	SharedFSNVMeOF: {
		"listStorageNvmeOfSubsystems", "createStorageNvmeOfSubsystem", "deleteStorageNvmeOfSubsystem",
		"listStorageNvmeOfHostAcls", "createStorageNvmeOfHostAcl", "deleteStorageNvmeOfHostAcl", "subsystemid", "hostnqn", 4420,
	},
}

func (s *sharedService) shareName() string {
	if s.mode == "" {
		return "pvc"
	}

	return "pvc-" + strings.ReplaceAll(s.dataID, "-", "")
}

func (s *sharedService) smbUser() string {
	identity := strings.ReplaceAll(s.dataID, "-", "")
	if len(identity) > 24 {
		identity = identity[:24]
	}

	return "csi-" + identity
}

func (s *sharedService) targetName() string {
	identity := s.fs.text("id")
	if s.mode != "" {
		identity = s.dataID
	}
	if s.protocol == SharedFSISCSI {
		return "iqn.2026-01.com.ablecloud:csi." + identity
	}

	return "nqn.2026-01.com.ablecloud:csi." + identity
}

func sharedPrincipal(protocol, nodeID, ip string) string {
	switch protocol {
	case SharedFSISCSI:
		return "iqn.2026-01.com.ablecloud:cks." + nodeID
	case SharedFSNVMeOF:
		return "nqn.2014-08.org.nvmexpress:uuid:" + nodeID
	default:
		return ip
	}
}

func (c *client) sharedResource(ctx context.Context, svc *sharedService) (sharedReply, error) {
	api, ok := protocols[svc.protocol]
	if !ok {
		return nil, errors.New("invalid SharedFS protocol")
	}
	values, err := c.sharedList(ctx, api.list, sharedArgs{"instanceid": svc.instance.text("id")})
	if err != nil {
		return nil, err
	}
	if svc.protocol == SharedFSNFS || svc.protocol == SharedFSSMB {
		share, err := oneShared(values, "name", svc.shareName())
		if err == nil && (svc.dataID == "" || (share.text("volumeid") != svc.dataID && share.text("volumeuuid") != svc.dataID)) {
			return nil, errors.New("SharedFS share name conflicts with a different or unverified DATA volume; check ownership in Mold")
		}

		return share, err
	}

	return oneShared(values, "targetname", svc.targetName())
}

func (c *client) createSharedResource(ctx context.Context, svc *sharedService, secrets map[string]string) (sharedReply, error) {
	api := protocols[svc.protocol]
	instance := svc.instance.text("id")
	params := sharedArgs{"instanceid": instance}
	intent := sharedArgs{"api": api.create}
	volumeID := svc.dataID
	switch svc.protocol {
	case SharedFSNFS, SharedFSSMB:
		importMode := "FORMAT_EMPTY"
		if svc.mode == SharedFSExisting {
			importMode = "MOUNT_EXISTING"
		}
		params["name"], params["volumeid"], params["importmode"] = svc.shareName(), volumeID, importMode
		intent["name"], intent["volumeid"] = svc.shareName(), volumeID
		if svc.mode != SharedFSExisting {
			params["filesystem"], params["createdirectory"], intent["createdirectory"] = "EXT4", true, true
		}
		if svc.protocol == SharedFSNFS && svc.mode != SharedFSExisting {
			params["owneruid"], params["ownergid"], params["mode"] = 65534, 65534, "0770"
			intent["posixchanges"] = sharedArgs{"ownerUid": 65534, "ownerGid": 65534, "mode": "0770"}
		}
		if svc.protocol == SharedFSNFS {
			params["deferapply"], params["rootsquash"] = true, true
		} else {
			cidrs, err := c.sharedClients(ctx, svc)
			if err != nil {
				return nil, err
			}
			clients := strings.Split(cidrs, ",")
			encoded, err := json.Marshal(clients)
			if err != nil {
				return nil, fmt.Errorf("encode SMB client addresses: %w", err)
			}
			if secrets["password"] == "" {
				return nil, errors.New("missing SharedFS SMB credentials")
			}
			params["clientcidrs"], params["guestok"], params["aclprincipaltype"], params["aclprincipal"], params["aclpassword"], params["aclpermission"] = string(encoded), false, "LOCAL_USER", svc.smbUser(), secrets["password"], sharedReadWrite
			intent["smbclientaccess"], intent["guestok"], intent["publicationrequired"] = sharedArgs{"cidrs": clients}, false, true
			intent["smbprincipal"], intent["smbprincipaltype"] = svc.smbUser(), "LOCAL_USER"
		}
	case SharedFSISCSI:
		params["targetname"], params["volumeid"], params["lun"] = svc.targetName(), volumeID, "0"
		intent["volumeid"] = volumeID
	case SharedFSNVMeOF:
		params["subsystemnqn"], params["allowanyhost"], params["engine"], params["transport"] = svc.targetName(), false, "KERNEL_NVMET", "tcp"
	default:
		return nil, errors.New("invalid SharedFS protocol")
	}
	if err := c.sharedConfigure(ctx, instance, "resource:"+svc.dataID, api.create, params, intent); err != nil {
		return nil, err
	}

	return c.sharedResource(ctx, svc)
}

func (c *client) sharedNamespace(ctx context.Context, svc *sharedService) (sharedReply, error) {
	rows, err := c.sharedList(ctx, "listStorageNvmeOfNamespaces", sharedArgs{"instanceid": svc.instance.text("id"), "subsystemnqn": svc.targetName()})
	if err != nil {
		return nil, err
	}

	return oneShared(rows, "volumeid", svc.dataID)
}

func (c *client) ensureSharedNamespace(ctx context.Context, svc *sharedService, targetID string) error {
	namespace, err := c.sharedNamespace(ctx, svc)
	if err == nil && namespace.text("id") != "" {
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	api := "createStorageNvmeOfNamespace"

	return c.sharedConfigure(ctx, svc.instance.text("id"), "namespace:"+svc.dataID, api,
		sharedArgs{"subsystemid": targetID, "namespaceid": "1", "volumeid": svc.dataID},
		sharedArgs{"api": api, "volumeid": svc.dataID})
}

func (c *client) sharedAccessList(ctx context.Context, protocol, id string) ([]sharedReply, error) {
	api := protocols[protocol]

	return c.sharedList(ctx, api.listACL, sharedArgs{api.aclRef: id})
}

// Only an exact host ACL is interchangeable with its /32 spelling.
func matchesSharedPrincipal(row sharedReply, protocol, p string) bool {
	if p == "" {
		return false
	}
	actual := row.text(protocols[protocol].principalField)
	if actual == "" {
		actual = row.text("principal")
	}

	return actual == p || (protocol == SharedFSNFS && actual == p+"/32")
}

func (c *client) grantSharedAccess(ctx context.Context, svc *sharedService, id, p string, secrets map[string]string) error {
	if svc.protocol == SharedFSSMB {
		return nil
	}
	api := protocols[svc.protocol]
	rows, err := c.sharedAccessList(ctx, svc.protocol, id)
	if err != nil {
		return err
	}
	for _, rule := range rows {
		if matchesSharedPrincipal(rule, svc.protocol, p) {
			return nil
		}
	}
	if svc.protocol != SharedFSNFS && len(rows) != 0 {
		for _, rule := range rows {
			prior := rule.text(api.principalField)
			if prior == "" {
				prior = rule.text("principal")
			}
			prefix := "iqn.2026-01.com.ablecloud:cks."
			if svc.protocol == SharedFSNVMeOF {
				prefix = "nqn.2014-08.org.nvmexpress:uuid:"
			}
			if !strings.HasPrefix(prior, prefix) {
				return fmt.Errorf("%w: SharedFS target %s has a foreign initiator; check ownership in Mold", ErrAlreadyExists, id)
			}
		}

		return fmt.Errorf("SharedFS target %s awaiting previous initiator release for %s; check the previous VolumeAttachment and session in Mold", id, p)
	}
	params := sharedArgs{api.aclRef: id, api.principalField: p}
	intent := sharedArgs{"api": api.createACL}
	switch svc.protocol {
	case SharedFSNFS:
		params["principaltype"], params["permission"], params["rootsquash"] = "IP_ADDRESS", sharedReadWrite, true
		intent["exportid"] = id
		intent["nfsclientpolicy"] = sharedArgs{"principal": p, "principaltype": "IP_ADDRESS", "permission": sharedReadWrite, "rootsquash": true}
	case SharedFSISCSI:
		if secrets["username"] == "" || secrets["password"] == "" {
			return errors.New("missing SharedFS CHAP credentials")
		}
		params["permission"], params["chapenabled"], params["chapusername"], params["chapsecret"] = sharedReadWrite, true, secrets["username"], secrets["password"]
	case SharedFSNVMeOF:
		params["dhchapenabled"] = false
	}
	// Use the current revision in the request key so re-attachment after ACL removal
	// does not replay a previously completed create-ACL operation.
	return c.sharedConfigure(ctx, svc.instance.text("id"), p+":"+strconv.Itoa(len(rows)), api.createACL, params, intent)
}

func (c *client) PublishSharedFS(ctx context.Context, ref SharedFSReference, nodeID string, secrets map[string]string) (*SharedFSPublish, error) {
	svc, err := c.referencedSharedService(ctx, ref)
	if err != nil {
		return nil, err
	}
	if svc.fs.text("state") != sharedReady || svc.vmState != "Running" || svc.dataID == "" || svc.ip == "" {
		return nil, fmt.Errorf("SharedFS %s awaits a Running VM, service IP and DATA before %s publication; keep the original PVC", ref.ID, ref.Protocol)
	}
	nodeIP, err := c.sharedNode(ctx, nodeID, svc.network)
	if err != nil {
		return nil, err
	}
	if err := c.ensureSharedProtocol(ctx, svc); err != nil {
		return nil, err
	}
	resource, err := c.sharedResource(ctx, svc)
	if errors.Is(err, ErrNotFound) {
		resource, err = c.createSharedResource(ctx, svc, secrets)
	}
	if err != nil {
		return nil, err
	}
	// A deferred NFS export is not published until the first scoped ACL.
	// Only allow that transition for the same DATA and export identity.
	deferred := svc.protocol == SharedFSNFS && resource.text("state") == sharedAllocated && resource.text("id") != ""
	if !deferred && (svc.protocol == SharedFSNFS || svc.protocol == SharedFSSMB) {
		if err := verifyPublishedShare(svc, resource); err != nil {
			return nil, err
		}
	}
	api := protocols[svc.protocol]
	receipt := &SharedFSPublish{Server: svc.ip, Port: api.port, DeviceID: svc.dataID}
	if svc.protocol == SharedFSNFS || svc.protocol == SharedFSSMB {
		receipt.Share = "/" + svc.shareName()
	} else {
		receipt.Target = svc.targetName()
		receipt.Initiator = sharedPrincipal(svc.protocol, nodeID, nodeIP)
	}
	if svc.protocol == SharedFSSMB {
		receipt.Username = svc.smbUser()
	}
	if svc.protocol == SharedFSNVMeOF {
		if err := c.ensureSharedNamespace(ctx, svc, resource.text("id")); err != nil {
			return nil, err
		}
		receipt.Unit = 1
	}
	if err := c.grantSharedAccess(ctx, svc, resource.text("id"), sharedPrincipal(svc.protocol, nodeID, nodeIP), secrets); err != nil {
		return nil, err
	}
	if deferred {
		published, err := c.sharedResource(ctx, svc)
		if err != nil {
			return nil, err
		}
		if published.text("id") != resource.text("id") {
			return nil, errors.New("SharedFS NFS export changed during ACL activation; check ownership in Mold")
		}
		if err := verifyPublishedShare(svc, published); err != nil {
			return nil, err
		}
	}

	return receipt, nil
}

func verifyPublishedShare(svc *sharedService, resource sharedReply) error {
	// Mold's default NFS layout has no separate directory bind. In that
	// layout only, require both the exact device and the canonical export.
	legacyNFS := svc.protocol == SharedFSNFS && resource.text("pathstatus") == "LEGACY" &&
		resource.text("mappingstatus") == "EXACT" && resource.text("runtimedevicepath") != "" &&
		svc.dataID != "" && resource.text("volumeuuid") == svc.dataID &&
		resource.text("volumemountpath") == "/srv/ablestack-storage/volumes/"+svc.dataID &&
		resource.text("path") == "/export/"+svc.shareName() &&
		resource.text("relativepath") == "export/"+svc.shareName()
	if resource.text("state") != sharedReady || (resource.text("pathstatus") != "VERIFIED" && !legacyNFS) {
		return fmt.Errorf("SharedFS %s share %s awaits Ready and DATA validation (path %s, mapping %s); check configuration history before retrying the same PVC", svc.protocol, resource.text("id"), resource.text("pathstatus"), resource.text("mappingstatus"))
	}

	return nil
}

func (c *client) UnpublishSharedFS(ctx context.Context, ref SharedFSReference, nodeID string) error {
	svc, err := c.referencedSharedService(ctx, ref)
	if err != nil {
		return err
	}
	if svc.protocol == SharedFSSMB {
		return nil
	}
	resource, err := c.sharedResource(ctx, svc)
	if err != nil {
		return err
	}
	ip := ""
	if svc.protocol == SharedFSNFS {
		ip, err = c.sharedNode(ctx, nodeID, svc.network)
		if err != nil {
			return err
		}
	}
	p := sharedPrincipal(svc.protocol, nodeID, ip)
	api := protocols[svc.protocol]
	acl, err := c.sharedAccessList(ctx, svc.protocol, resource.text("id"))
	if err != nil {
		return err
	}
	for _, item := range acl {
		if !matchesSharedPrincipal(item, svc.protocol, p) {
			continue
		}
		intent := sharedArgs{"api": api.removeACL, "resourceid": item.text("id")}
		if svc.protocol == SharedFSNFS {
			intent["nfsclientpolicy"] = sharedArgs{}
		}

		if item.text("id") == "" {
			return errors.New("SharedFS ACL identity unavailable")
		}
		if err := c.sharedConfigure(ctx, svc.instance.text("id"), item.text("id"), api.removeACL, sharedArgs{"id": item.text("id")}, intent); err != nil {
			return err
		}
		after, err := c.sharedAccessList(ctx, svc.protocol, resource.text("id"))
		if err != nil {
			return err
		}
		for _, remaining := range after {
			if remaining.text("id") == item.text("id") || matchesSharedPrincipal(remaining, svc.protocol, p) {
				return fmt.Errorf("SharedFS access for node %s is still present on %s; waiting for verified removal", nodeID, resource.text("id"))
			}
		}

		return nil
	}

	return nil
}

func (c *client) DeleteSharedFS(ctx context.Context, ref SharedFSReference) error {
	if ref.Mode == SharedFSExisting {
		return nil
	}
	id := ref.ID
	if ref.Mode == SharedFSNew && c.clusterUUID != "" {
		name := sharedName(c.clusterUUID, ref.PVCID, ref.Protocol)
		rows, err := c.sharedList(ctx, "listSharedFileSystems", sharedArgs{"name": name})
		if err != nil {
			return err
		}
		match, err := oneShared(rows, "name", name)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if match.text("id") != id {
			return ErrAlreadyExists
		}
	}
	svc, err := c.referencedSharedService(ctx, ref)
	if errors.Is(err, ErrNotFound) && ref.Mode == SharedFSReuse {
		return c.confirmSharedDataGone(ctx, ref.BackingID)
	}
	if err != nil {
		return err
	}
	if err := c.deleteSharedEndpoint(ctx, svc, ref.Mode == SharedFSNew && c.clusterUUID != "" && ref.PVCID != ""); err != nil {
		return err
	}
	if ref.Mode == SharedFSReuse {
		return c.deleteReusedSharedData(ctx, svc)
	}

	return c.destroyOwnedSharedService(ctx, svc)
}

func (c *client) deleteSharedEndpoint(ctx context.Context, svc *sharedService, dedicated bool) error {
	resource, err := c.sharedResource(ctx, svc)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	instance := svc.instance.text("id")
	remove := func(api, id string) error {
		if id == "" || instance == "" {
			return errors.New("missing SharedFS endpoint identity")
		}
		// Only DeleteSharedFS has validated this dedicated service against the cluster and PVC.
		return c.configureSharedResource(ctx, instance, id, api, sharedArgs{"id": id}, sharedArgs{"api": api, "resourceid": id}, dedicated)
	}
	if svc.protocol == SharedFSNVMeOF {
		namespace, err := c.sharedNamespace(ctx, svc)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if namespace != nil {
			if err := remove("deleteStorageNvmeOfNamespace", namespace.text("id")); err != nil {
				return err
			}
		}
	}

	return remove(protocols[svc.protocol].remove, resource.text("id"))
}

func (c *client) deleteReusedSharedData(ctx context.Context, svc *sharedService) error {
	vol, err := c.GetVolumeByID(ctx, svc.dataID)
	if errors.Is(err, ErrNotFound) {
		return c.confirmSharedDataGone(ctx, svc.dataID)
	}
	if err != nil {
		return err
	}
	ownedName := vol.Name
	if ownedName == "" || ownedName != svc.ownedDataName {
		return errors.New("SharedFS DATA no longer matches this PVC")
	}
	if vol.VirtualMachineID != "" && vol.VirtualMachineID != svc.fs.text("virtualmachineid") {
		return errors.New("SharedFS DATA moved to another VM")
	}
	if vol.VirtualMachineID != "" {
		instance := svc.instance.text("id")
		if err := c.sharedJob(ctx, "detachStorageServiceBackingVolume",
			sharedArgs{"instanceid": instance, "volumeid": svc.dataID}); err != nil {
			return err
		}
		// Mold validates that the volume is unused during detach. Confirm that the
		// job released the backing volume before passing it to DeleteVolume.
		vol, err = c.GetVolumeByID(ctx, svc.dataID)
		if errors.Is(err, ErrNotFound) {
			return c.confirmSharedDataGone(ctx, svc.dataID)
		}
		if err != nil {
			return err
		}
		if vol.VirtualMachineID != "" {
			return errors.New("the SharedFS DATA is still attached after the Mold detach job")
		}
	}

	if vol.VirtualMachineID != "" || vol.Name == "" || vol.Name != ownedName {
		return errors.New("SharedFS DATA ownership changed during detach")
	}
	if err := c.DeleteVolume(ctx, svc.dataID); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}

	return c.confirmSharedDataGone(ctx, svc.dataID)
}

// The SDK's GetVolumeByID can map a failed lookup with count zero to ErrNotFound.
// Require a successful, explicitly empty list before releasing the PVC credentials.
func (c *client) confirmSharedDataGone(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("missing SharedFS DATA identity")
	}
	result, err := c.sharedCall(ctx, sharedListVolumes, sharedArgs{"id": id})
	if err != nil {
		return err
	}
	if result.text("count") != "0" || len(result.rows("volume")) != 0 {
		return fmt.Errorf("SharedFS DATA %s deletion not confirmed; inspect the remaining volume in Mold", id)
	}

	return nil
}

func (c *client) destroyOwnedSharedService(ctx context.Context, svc *sharedService) error {
	id := svc.fs.text("id")
	result, err := c.sharedCall(ctx, "getSharedFileSystemDeletionImpact", sharedArgs{"id": id})
	if err != nil {
		return err
	}
	var impact struct {
		Success bool `json:"success"`
		Result  struct {
			Fingerprint  string `json:"fingerprint"`
			SharedFSUUID string `json:"sharedfsuuid"`
			Supported    bool   `json:"supported"`
			Volumes      []struct {
				UUID         string `json:"uuid"`
				Type         string `json:"type"`
				Origin       string `json:"origin"`
				Deletable    bool   `json:"deletable"`
				ExternalRefs bool   `json:"externalrefs"`
			} `json:"volumes"`
		} `json:"result"`
	}
	if err := json.Unmarshal(result["sharedfsdeletion"], &impact); err != nil {
		// The API response object may already have been unwrapped by the SDK.
		if err := json.Unmarshal(result["result"], &impact.Result); err != nil {
			return errors.New("missing SharedFS deletion impact")
		}
		impact.Success = true
	}
	if !impact.Success || !impact.Result.Supported || impact.Result.SharedFSUUID != id || impact.Result.Fingerprint == "" {
		return errors.New("the SharedFS deletion impact is not verified")
	}
	found := false
	for _, v := range impact.Result.Volumes {
		if v.Type != "DATADISK" {
			continue
		}
		if v.UUID != svc.dataID || !v.Deletable || v.ExternalRefs || v.Origin != "CREATED_WITH_SERVICE" {
			return errors.New("the SharedFS deletion impact includes unowned DATA")
		}
		found = true
	}
	if !found {
		return errors.New("the SharedFS DATA was not present in deletion impact")
	}

	return c.sharedJob(ctx, "destroySharedFileSystem", sharedArgs{
		"id": id, "forced": true, "expunge": true, "requestid": requestUUID(id + ":delete"),
		"planfingerprint": impact.Result.Fingerprint, "confirmresource": svc.fs.text("name"), "volumepolicy": "DELETE_SELECTED",
		"deletevolumeids": svc.dataID, "confirmdataloss": true,
	})
}
