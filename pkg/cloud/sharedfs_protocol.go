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
	"strings"
)

type protocolAPI struct {
	list, create, remove                                  string
	listACL, createACL, removeACL, aclRef, principalField string
	port                                                  int
}

var protocols = map[string]protocolAPI{
	"nfs": {"listStorageNfsExports", "createStorageNfsExport", "deleteStorageNfsExport",
		"listStorageNfsAcls", "createStorageNfsAcl", "deleteStorageNfsAcl", "exportid", "principal", 2049},
	"smb": {"listStorageSmbShares", "createStorageSmbShare", "deleteStorageSmbShare",
		"", "", "", "", "", 445},
	"iscsi": {"listStorageIscsiTargets", "createStorageIscsiTarget", "deleteStorageIscsiTarget",
		"listStorageIscsiAcls", "createStorageIscsiAcl", "deleteStorageIscsiAcl", "targetid", "initiatoriqn", 3260},
	"nvmeof": {"listStorageNvmeOfSubsystems", "createStorageNvmeOfSubsystem", "deleteStorageNvmeOfSubsystem",
		"listStorageNvmeOfHostAcls", "createStorageNvmeOfHostAcl", "deleteStorageNvmeOfHostAcl", "subsystemid", "hostnqn", 4420},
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
	if s.protocol == "iscsi" {
		return "iqn.2026-01.com.ablecloud:csi." + identity
	}
	return "nqn.2026-01.com.ablecloud:csi." + identity
}

func sharedPrincipal(protocol, nodeID, ip string) string {
	switch protocol {
	case "iscsi":
		return "iqn.2026-01.com.ablecloud:cks." + nodeID
	case "nvmeof":
		return "nqn.2014-08.org.nvmexpress:uuid:" + nodeID
	default:
		return ip
	}
}

func (c *client) sharedResource(ctx context.Context, svc *sharedService) (sharedReply, error) {
	api, ok := protocols[svc.protocol]
	if !ok {
		return nil, fmt.Errorf("invalid SharedFS protocol")
	}
	values, err := c.sharedList(ctx, api.list, sharedArgs{"instanceid": svc.instance.text("id")})
	if err != nil {
		return nil, err
	}
	if svc.protocol == "nfs" || svc.protocol == "smb" {
		return oneShared(values, "name", svc.shareName())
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
	case "nfs", "smb":
		importMode := "FORMAT_EMPTY"
		if svc.mode == "sharedfs-existing" {
			importMode = "MOUNT_EXISTING"
		}
		params["name"], params["volumeid"], params["importmode"] = svc.shareName(), volumeID, importMode
		intent["name"], intent["volumeid"] = svc.shareName(), volumeID
		if svc.mode != "sharedfs-existing" {
			params["filesystem"], params["createdirectory"], intent["createdirectory"] = "EXT4", true, true
		}
		if svc.protocol == "nfs" {
			params["deferapply"], params["rootsquash"] = true, true
			if svc.mode != "sharedfs-existing" {
				params["owneruid"], params["ownergid"], params["mode"] = 65534, 65534, "0770"
				intent["posixchanges"] = sharedArgs{"ownerUid": 65534, "ownerGid": 65534, "mode": "0770"}
			}
		} else {
			cidrs, err := c.sharedClients(ctx, svc)
			if err != nil {
				return nil, err
			}
			clients := strings.Split(cidrs, ",")
			encoded, _ := json.Marshal(clients)
			if secrets["password"] == "" {
				return nil, fmt.Errorf("missing SharedFS SMB credentials")
			}
			params["clientcidrs"], params["guestok"], params["aclprincipaltype"], params["aclprincipal"], params["aclpassword"], params["aclpermission"] =
				string(encoded), false, "LOCAL_USER", svc.smbUser(), secrets["password"], "READ_WRITE"
			intent["smbclientaccess"], intent["guestok"], intent["publicationrequired"] = sharedArgs{"cidrs": clients}, false, true
			intent["smbprincipal"], intent["smbprincipaltype"] = svc.smbUser(), "LOCAL_USER"
		}
	case "iscsi":
		params["targetname"], params["volumeid"], params["lun"] = svc.targetName(), volumeID, "0"
		intent["volumeid"] = volumeID
	case "nvmeof":
		params["subsystemnqn"], params["allowanyhost"], params["engine"], params["transport"] = svc.targetName(), false, "KERNEL_NVMET", "tcp"
	default:
		return nil, fmt.Errorf("invalid SharedFS protocol")
	}
	if err := c.sharedConfigure(ctx, instance, "resource:"+svc.dataID, api.create, params, intent); err != nil {
		return nil, err
	}
	return c.sharedResource(ctx, svc)
}

func (c *client) sharedNamespace(ctx context.Context, svc *sharedService, targetID string) (sharedReply, error) {
	rows, err := c.sharedList(ctx, "listStorageNvmeOfNamespaces", sharedArgs{"subsystemid": targetID})
	if err != nil {
		return nil, err
	}
	return oneShared(rows, "volumeid", svc.dataID)
}

func (c *client) ensureSharedNamespace(ctx context.Context, svc *sharedService, targetID string) error {
	namespace, err := c.sharedNamespace(ctx, svc, targetID)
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

func (c *client) grantSharedAccess(ctx context.Context, svc *sharedService, id, p string, secrets map[string]string) error {
	if svc.protocol == "smb" {
		return nil
	}
	api := protocols[svc.protocol]
	rows, err := c.sharedAccessList(ctx, svc.protocol, id)
	if err != nil {
		return err
	}
	for _, rule := range rows {
		if rule.text("principal") == p || rule.text(api.principalField) == p {
			return nil
		}
	}
	if svc.protocol != "nfs" && len(rows) != 0 {
		return fmt.Errorf("%w: SharedFS block target has a different initiator", ErrAlreadyExists)
	}
	params := sharedArgs{api.aclRef: id, api.principalField: p}
	intent := sharedArgs{"api": api.createACL}
	switch svc.protocol {
	case "nfs":
		params["principaltype"], params["permission"], params["rootsquash"] = "IP_ADDRESS", "READ_WRITE", true
		intent["exportid"] = id
		intent["nfsclientpolicy"] = sharedArgs{"principal": p, "principaltype": "IP_ADDRESS", "permission": "READ_WRITE", "rootsquash": true}
	case "iscsi":
		if secrets["username"] == "" || secrets["password"] == "" {
			return fmt.Errorf("missing SharedFS CHAP credentials")
		}
		params["permission"], params["chapenabled"], params["chapusername"], params["chapsecret"] =
			"READ_WRITE", true, secrets["username"], secrets["password"]
	case "nvmeof":
		if secrets["dhchap-key"] == "" {
			return fmt.Errorf("missing SharedFS NVMe-oF credentials")
		}
		params["dhchapenabled"], params["dhchapkey"] = true, secrets["dhchap-key"]
	}
	// Use the current revision in the request key so re-attachment after ACL removal
	// does not replay a previously completed create-ACL operation.
	return c.sharedConfigure(ctx, svc.instance.text("id"), p+":"+fmt.Sprint(len(rows)), api.createACL, params, intent)
}

func (c *client) PublishSharedFS(ctx context.Context, ref SharedFSReference, nodeID string, secrets map[string]string) (*SharedFSPublish, error) {
	svc, err := c.referencedSharedService(ctx, ref)
	if err != nil {
		return nil, err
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
	api := protocols[svc.protocol]
	receipt := &SharedFSPublish{Server: svc.ip, Port: api.port, DeviceID: svc.dataID}
	if svc.protocol == "nfs" || svc.protocol == "smb" {
		receipt.Share = "/" + svc.shareName()
	} else {
		receipt.Target = svc.targetName()
		receipt.Initiator = sharedPrincipal(svc.protocol, nodeID, nodeIP)
	}
	if svc.protocol == "smb" {
		receipt.Username = svc.smbUser()
	}
	if svc.protocol == "nvmeof" {
		if err := c.ensureSharedNamespace(ctx, svc, resource.text("id")); err != nil {
			return nil, err
		}
		receipt.Unit = 1
	}
	if err := c.grantSharedAccess(ctx, svc, resource.text("id"), sharedPrincipal(svc.protocol, nodeID, nodeIP), secrets); err != nil {
		return nil, err
	}
	return receipt, nil
}

func (c *client) UnpublishSharedFS(ctx context.Context, ref SharedFSReference, nodeID string) error {
	svc, err := c.referencedSharedService(ctx, ref)
	if err != nil {
		return err
	}
	if svc.protocol == "smb" {
		return nil
	}
	resource, err := c.sharedResource(ctx, svc)
	if err != nil {
		return err
	}
	ip := ""
	if svc.protocol == "nfs" {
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
		if item.text("principal") != p && item.text(api.principalField) != p {
			continue
		}
		intent := sharedArgs{"api": api.removeACL, "resourceid": item.text("id")}
		if svc.protocol == "nfs" {
			intent["nfsclientpolicy"] = sharedArgs{}
		}
		return c.sharedConfigure(ctx, svc.instance.text("id"), item.text("id"), api.removeACL, sharedArgs{"id": item.text("id")}, intent)
	}
	return nil
}

func (c *client) DeleteSharedFS(ctx context.Context, ref SharedFSReference) error {
	if ref.Mode == "sharedfs-existing" {
		return nil
	}
	id := ref.ID
	if ref.Mode == "sharedfs" && c.clusterUUID != "" {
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
	if errors.Is(err, ErrNotFound) && ref.Mode == "sharedfs-reuse" {
		_, dataErr := c.GetVolumeByID(ctx, ref.BackingID)
		if errors.Is(dataErr, ErrNotFound) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	api, ok := protocols[svc.protocol]
	if !ok || ref.Protocol != svc.protocol {
		return fmt.Errorf("SharedFS protocol does not match its handle")
	}
	resource, err := c.sharedResource(ctx, svc)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if resource != nil {
		if svc.protocol == "nvmeof" {
			ns, err := c.sharedNamespace(ctx, svc, resource.text("id"))
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if ns != nil {
				remove := "deleteStorageNvmeOfNamespace"
				if err := c.sharedConfigure(ctx, svc.instance.text("id"), ns.text("id"), remove, sharedArgs{"id": ns.text("id")}, sharedArgs{"api": remove, "resourceid": ns.text("id")}); err != nil {
					return err
				}
			}
		}
		if err := c.sharedConfigure(ctx, svc.instance.text("id"), resource.text("id"), api.remove, sharedArgs{"id": resource.text("id")}, sharedArgs{"api": api.remove, "resourceid": resource.text("id")}); err != nil {
			return err
		}
	}
	if ref.Mode == "sharedfs-reuse" {
		vol, err := c.GetVolumeByID(ctx, ref.BackingID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if vol.VirtualMachineID != "" {
			api := "detachStorageServiceBackingVolume"
			err := c.sharedConfigure(ctx, svc.instance.text("id"), ref.BackingID, api,
				sharedArgs{"instanceid": svc.instance.text("id"), "volumeid": ref.BackingID},
				sharedArgs{"api": api, "volumeid": ref.BackingID})
			if err != nil {
				return err
			}
		}

		return c.DeleteVolume(ctx, ref.BackingID)
	}

	result, err := c.sharedCall(ctx, "getSharedFileSystemDeletionImpact", sharedArgs{"id": id})
	if err != nil {
		return err
	}
	var impact struct {
		Success bool
		Result  struct {
			Fingerprint  string
			SharedFSUUID string `json:"sharedfsuuid"`
			Supported    bool
			Volumes      []struct {
				UUID, Type, Origin      string
				Deletable, ExternalRefs bool
			}
		}
	}
	if err := json.Unmarshal(result["sharedfsdeletion"], &impact); err != nil {
		// The API response object may already have been unwrapped by the SDK.
		if err := json.Unmarshal(result["result"], &impact.Result); err != nil {
			return fmt.Errorf("missing SharedFS deletion impact")
		}
		impact.Success = true
	}
	if !impact.Success || !impact.Result.Supported || impact.Result.SharedFSUUID != id || impact.Result.Fingerprint == "" {
		return fmt.Errorf("SharedFS deletion impact is not verified")
	}
	found := false
	for _, v := range impact.Result.Volumes {
		if v.Type != "DATADISK" {
			continue
		}
		if v.UUID != svc.dataID || !v.Deletable || v.ExternalRefs || v.Origin != "CREATED_WITH_SERVICE" {
			return fmt.Errorf("SharedFS deletion impact includes unowned DATA")
		}
		found = true
	}
	if !found {
		return fmt.Errorf("SharedFS DATA was not present in deletion impact")
	}
	return c.sharedJob(ctx, "destroySharedFileSystem", sharedArgs{
		"id": id, "forced": true, "expunge": true, "requestid": requestUUID(id + ":delete"),
		"planfingerprint": impact.Result.Fingerprint, "confirmresource": svc.fs.text("name"), "volumepolicy": "DELETE_SELECTED",
		"deletevolumeids": svc.dataID, "confirmdataloss": true,
	})
}
