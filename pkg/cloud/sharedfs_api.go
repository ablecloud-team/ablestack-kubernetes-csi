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
	"crypto/md5" // #nosec G501 -- required for UUID v3 request IDs, never used for authentication.
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ablecloud-team/ablestack-mold-go/v2/cloudstack"
)

type (
	sharedArgs  map[string]interface{}
	sharedReply map[string]json.RawMessage
)

func (r sharedReply) text(key string) string {
	var s string
	if json.Unmarshal(r[key], &s) == nil {
		return s
	}

	return string(r[key])
}

func (r sharedReply) number(key string) int64 {
	n, _ := strconv.ParseInt(r.text(key), 10, 64)

	return n
}

func (r sharedReply) rows(key string) []sharedReply {
	var values []sharedReply
	_ = json.Unmarshal(r[key], &values)

	return values
}

func (c *client) sharedCall(ctx context.Context, api string, args sharedArgs) (sharedReply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	http, ok := c.Custom.(interface {
		CustomRequest(string, *cloudstack.CustomServiceParams, interface{}) error
	})
	if !ok {
		return nil, errors.New("the Mold custom API unavailable")
	}
	p := &cloudstack.CustomServiceParams{}
	for key, value := range args {
		if value != "" {
			p.SetParam(key, value)
		}
	}
	if c.projectID != "" {
		p.SetParam("projectid", c.projectID)
	}
	var result sharedReply
	if err := http.CustomRequest(api, p, &result); err != nil {
		// Storage configuration operations may contain authentication values.
		if sensitiveSharedArgs(args) {
			return nil, fmt.Errorf("the Mold server: %s submission failed; check configuration history (sensitive details withheld)", api)
		}

		return nil, fmt.Errorf("the Mold %s request failed: %w", api, storageAPIError(err))
	}

	return result, nil
}

func sensitiveSharedArgs(args sharedArgs) bool {
	for name := range args {
		if strings.Contains(name, "password") || strings.Contains(name, "secret") || strings.Contains(name, "dhchapkey") {
			return true
		}
	}

	return false
}

func (c *client) sharedList(ctx context.Context, api string, args sharedArgs) ([]sharedReply, error) {
	result, err := c.sharedCall(ctx, api, args)
	if err != nil {
		return nil, err
	}
	for key, value := range result {
		if len(value) != 0 && value[0] == '[' {
			return result.rows(key), nil
		}
	}

	return nil, nil
}

func oneShared(values []sharedReply, field, wanted string) (sharedReply, error) {
	var found sharedReply
	for _, r := range values {
		if field == "" || r.text(field) == wanted {
			if found != nil {
				return nil, ErrAlreadyExists
			}
			found = r
		}
	}
	if found == nil {
		return nil, ErrNotFound
	}

	return found, nil
}

func requestUUID(name string) string {
	sum := md5.Sum([]byte(name)) // #nosec G401 -- matches Java UUID.nameUUIDFromBytes for the creation journal.
	sum[6] = (sum[6] & 0x0f) | 0x30
	sum[8] = (sum[8] & 0x3f) | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:])
}

func (c *client) sharedJob(ctx context.Context, api string, args sharedArgs) error {
	result, err := c.sharedCall(ctx, api, args)
	if err != nil {
		return err
	}
	if job := result.text("jobid"); job != "" {
		_, err := c.GetAsyncJobResult(job, 8)
		if errors.Is(err, cloudstack.AsyncTimeoutErr) {
			return fmt.Errorf("the Mold %s job is still running", api)
		}
		if err != nil {
			if sensitiveSharedArgs(args) {
				return fmt.Errorf("the Mold server: %s job failed; check configuration history (sensitive details withheld)", api)
			}

			return fmt.Errorf("the Mold %s job failed: %w", api, storageAPIError(err))
		}
	}

	return nil
}

func (c *client) sharedConfigure(ctx context.Context, instance, key, api string, args, intent sharedArgs) error {
	return c.configureSharedResource(ctx, instance, key, api, args, intent, false)
}

func (c *client) configureSharedResource(ctx context.Context, instance, key, api string, args, intent sharedArgs, ownedEndpoint bool) error {
	for attempt := 0; ; attempt++ {
		err := c.configureOnce(ctx, instance, key, api, args, intent, ownedEndpoint)
		if !errors.Is(err, errSharedWriter) || attempt >= 5 {
			return err
		}
		if err := waitSharedWriter(ctx, attempt); err != nil {
			return err
		}
	}
}

const (
	sharedPreflightReady      = "READY"
	sharedStageCanceled       = "CANCELLED" //nolint:misspell // Exact Mold wire value.
	sharedPreparationRejected = "PREPARATION_REJECTED"
	sharedEnableProtocol      = "enableStorageServiceProtocol"
	sharedAllocated           = "Allocated"
)

var errResumeMountedSMB = errors.New("the Mold server confirmed interrupted dedicated SMB preparation")

var errSharedPreparationRechecked = errors.New("the Mold server confirmed non-application after preparation")

var errSharedWriter = errors.New("the Mold SharedFS configuration writer active")

func waitSharedWriter(ctx context.Context, attempt int) error {
	base := time.Second << min(attempt, 3)
	// Non-security jitter to avoid synchronized observation by multiple controllers.
	delay := time.NewTimer(base + time.Duration(rand.Int64N(int64(base/2)))) // #nosec G404
	defer delay.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-delay.C:
		return nil
	}
}

// Only a specific ACL selected by Unpublish may be retried after Mold
// confirms non-application at the same revision. Endpoint deletion requires independent ownership checks.
func retryableSharedACLRemoval(intent sharedArgs) bool {
	id, ok := intent["resourceid"].(string)
	if !ok || id == "" {
		return false
	}
	switch intent["api"] {
	case "deleteStorageIscsiAcl", "deleteStorageNfsAcl", "deleteStorageNvmeOfHostAcl":
		return true
	}

	return false
}

func sharedRollback(state, op sharedReply, intent sharedArgs, ownedEndpoint bool, request string, cause error) error {
	if op.text("nextaction") != "RECHECK" {
		return cause
	}
	code := op.text("failurecode")
	ready := state.text("status") == sharedPreflightReady && state.text("revision") == op.text("baserevision")
	if ready {
		switch code {
		case "PREPARATION_INTERRUPTED":
			if intent["api"] == "createStorageSmbShare" && intent["name"] == "pvc" {
				if op.text("mountedresumeversion") == "1" {
					return errResumeMountedSMB
				}

				return errors.New("interrupted SMB preparation requires mounted DATA recovery support in Mold; preserve the PVC")
			}

			return errSharedPreparationRechecked
		case "RESOURCE_OBSERVATION_UNAVAILABLE", sharedPreparationRejected:
			if (ownedEndpoint && code == sharedPreparationRejected && op.text("operationid") != "" &&
				(intent["api"] == "deleteStorageSmbShare" || intent["api"] == "deleteStorageIscsiTarget")) || retryableSharedACLRemoval(intent) ||
				intent["api"] == "createStorageIscsiAcl" || intent["api"] == "createStorageSmbShare" {
				return errSharedPreparationRechecked
			}
		}
	}
	switch code {
	case sharedPreparationRejected, "RESOURCE_OBSERVATION_UNAVAILABLE", "PREPARATION_INTERRUPTED":
		return fmt.Errorf("the Mold server: request %s was not applied (%s); inspect configuration history before retrying", request, code)
	}

	return cause
}

// Query only the operation bound to this mutation. Never resubmit an ambiguous write here.
func (c *client) observeSharedWrite(ctx context.Context, instance, request string, intent sharedArgs, revision int64, cause error, ownedEndpoint bool) error {
	query := maps.Clone(intent)
	query["previousrequestid"] = request
	wire, err := json.Marshal(query)
	if err != nil {
		return cause
	}
	for attempt := range 6 {
		report, err := c.sharedCall(ctx, "preflightStorageServiceConfiguration", sharedArgs{"instanceid": instance, "intent": string(wire)})
		if err != nil {
			return cause
		}
		var state sharedReply
		if json.Unmarshal(report["configurationpreflight"], &state) != nil {
			return cause
		}
		check, err := oneShared(state.rows("checks"), "code", "PREVIOUS_REQUEST")
		if err != nil {
			return cause
		}
		var op sharedReply
		if json.Unmarshal(check["operation"], &op) != nil || op.text("baserevision") != strconv.FormatInt(revision, 10) {
			return cause
		}
		switch op.text("state") {
		case "ROLLED_BACK":
			return sharedRollback(state, op, intent, ownedEndpoint, request, cause)
		case "COMMITTED":
			return nil
		case "RECOVERY_REQUIRED":
			return fmt.Errorf("the Mold server: SharedFS request %s requires recovery in the operation history before retry", request)
		case "PENDING", "RUNNING":
			if attempt == 5 {
				return fmt.Errorf("the Mold server: SharedFS request %s still running; check operation history", request)
			}
			if err := waitSharedWriter(ctx, attempt); err != nil {
				return err
			}
		default:
			return cause
		}
	}

	return cause
}

func (c *client) configureOnce(ctx context.Context, instance, key, api string, args, intent sharedArgs, ownedEndpoint bool) error {
	preflight, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("encode the Mold %s intent: %w", api, err)
	}
	report, err := c.sharedCall(ctx, "preflightStorageServiceConfiguration", sharedArgs{"instanceid": instance, "intent": string(preflight)})
	if err != nil {
		return err
	}
	var observation struct {
		Status      string `json:"status"`
		Revision    int64  `json:"revision"`
		Fingerprint string `json:"fingerprint"`
		Checks      []struct {
			Code     string `json:"code"`
			Blocking bool   `json:"blocking"`
		} `json:"checks"`
		Impact struct {
			AckRequired bool `json:"ackrequired"`
		} `json:"impact"`
	}
	if err := json.Unmarshal(report["configurationpreflight"], &observation); err != nil {
		return fmt.Errorf("the Mold %s returned no configuration observation", api)
	}
	busy := false
	for _, check := range observation.Checks {
		if check.Blocking {
			if check.Code == "CONFIGURATION_WRITER_ACTIVE" || check.Code == "RUNTIME_WRITER_ACTIVE" {
				busy = true

				continue
			}
			if check.Code == "SMB_CLIENT_ACCESS_LISTENER_FAMILY_UNSUPPORTED" {
				return fmt.Errorf("the Mold server: SMB requires explicit IPv4 listeners for client ACLs. Review SharedFS %s endpoints before retry (%s)", instance, check.Code)
			}

			return fmt.Errorf("the Mold %s preflight is blocked: %s", api, check.Code)
		}
	}
	if busy {
		return errSharedWriter
	}
	if observation.Status != sharedPreflightReady {
		return fmt.Errorf("the Mold %s configuration is not ready", api)
	}
	args = maps.Clone(args)
	args["expectedrevision"] = observation.Revision
	request := requestUUID(instance + ":" + api + ":" + key + ":" + strconv.FormatInt(observation.Revision, 10))
	if observation.Impact.AckRequired {
		if api == sharedEnableProtocol && args["protocol"] == "SMB" {
			return fmt.Errorf("SMB listener change requires administrator review in Mold for instance %s before retry", instance)
		}
		if observation.Fingerprint == "" {
			return fmt.Errorf("the Mold %s returned no impact fingerprint", api)
		}
		args["impactack"] = observation.Fingerprint
	}

	return c.submitSharedWrite(ctx, instance, api, args, intent, ownedEndpoint, observation.Revision, request)
}

func (c *client) submitSharedWrite(ctx context.Context, instance, api string, args, intent sharedArgs, ownedEndpoint bool, revision int64, request string) error {
	// Use a bounded, deterministic chain. Each successor requires a new
	// non-application receipt and READY preflight at the unchanged revision.
	for attempt := 0; ; attempt++ {
		args["requestid"] = request
		err := c.sharedJob(ctx, api, args)
		if err == nil {
			return nil
		}

		observed := c.observeSharedWrite(ctx, instance, request, intent, revision, err, ownedEndpoint)
		if errors.Is(observed, errResumeMountedSMB) && attempt == 0 {
			// The original public arguments are part of Mold's receipt. The
			// server checks their digest and only mounts the original DATA.
			args["requestid"] = requestUUID(request + ":resume-mounted")

			return c.sharedJob(ctx, api, args)
		}
		if !errors.Is(observed, errSharedPreparationRechecked) {
			return observed
		}
		// Historical failures share deterministic IDs across controller restarts.
		// Allow a final, delayed ACL-only attempt after three explicit receipts.
		// Do not extend the budget for endpoint deletion or any create.
		if attempt == 2 && retryableSharedACLRemoval(intent) {
			if err := waitSharedWriter(ctx, attempt); err != nil {
				return err
			}
		} else if attempt >= 2 {
			return fmt.Errorf("the Mold server: %s request %s was not applied after rechecks; inspect configuration history", api, request)
		}
		request = requestUUID(request + ":rechecked")
	}
}

func (c *client) clusterForSharedFS(ctx context.Context, networkID string) (sharedReply, error) {
	if c.clusterUUID == "" {
		return nil, errors.New("the SharedFS requires a CKS cluster UUID")
	}
	rows, err := c.sharedList(ctx, "listKubernetesClusters", sharedArgs{"id": c.clusterUUID})
	if err != nil {
		return nil, err
	}

	return oneShared(rows, "networkid", networkID)
}

func sharedName(clusterID, pvcID, protocol string) string {
	return "cks-pvc-" + strings.ReplaceAll(clusterID, "-", "") + "-" + strings.ReplaceAll(pvcID, "-", "") + "-" + protocol
}

// Retry only a start failure identified by the original Mold creation receipt.
// A canceled journal is terminal. Never replace the PVC or manufacture a new ID.
func retrySharedStart(fs sharedReply, name string) bool {
	return fs.text("state") == "Error" && fs.text("creationstage") == "START_RETRY" &&
		fs.text("backingmode") == "NEW" && fs.text("name") == name &&
		fs.text("creationrequestid") == requestUUID(name) && fs.text("id") != "" &&
		fs.text("virtualmachineid") != "" && fs.text("vmstate") == "Stopped"
}

func (c *client) CreateSharedFS(ctx context.Context, req SharedFSRequest) (*SharedFSVolume, error) {
	cluster, err := c.clusterForSharedFS(ctx, req.NetworkID)
	if err != nil {
		return nil, err
	}
	if len(req.AllowedZones) != 0 && !slices.Contains(req.AllowedZones, cluster.text("zoneid")) {
		return nil, errors.New("the CKS zone is outside the requested SharedFS topology")
	}
	if req.ExistingSharedFSID != "" {
		return c.createSharedDataVolume(ctx, req, cluster)
	}

	name := sharedName(cluster.text("id"), req.Name, req.Protocol)
	result, err := c.sharedList(ctx, "listSharedFileSystems", sharedArgs{"name": name})
	if err != nil {
		return nil, err
	}
	fs, err := oneShared(result, "name", name)
	if err == nil && fs.text("state") == "Error" {
		switch fs.text("creationstage") {
		case sharedStageCanceled:
			return nil, fmt.Errorf("the Mold server: SharedFS %s allocation canceled; check VM start events and confirm cleanup in Mold before a new request. No automatic replacement", fs.text("id"))
		case "CLEANUP_PENDING", "CORRUPT", "OBSERVATION_PENDING":
			return nil, fmt.Errorf("the Mold server: SharedFS %s requires operator review in Mold (%s); preserve the PVC and DATA", fs.text("id"), fs.text("creationstage"))
		}
	}
	if errors.Is(err, ErrNotFound) || (err == nil && retrySharedStart(fs, name)) {
		params := sharedArgs{
			"name": name, "requestid": requestUUID(name), "zoneid": cluster.text("zoneid"),
			"networkid": req.NetworkID, "diskofferingid": req.DiskOfferingID, "storageid": req.StorageID,
			"serviceofferingid": req.ServiceOfferingID, "filesystem": "ext4", "size": req.SizeGiB,
			"initialfilebacking": false,
		}
		if req.RootDiskGiB > 0 {
			params["rootdisksize"] = req.RootDiskGiB
		}
		if err := c.sharedJob(ctx, "createSharedFileSystem", params); err != nil {
			return nil, err
		}
		result, err = c.sharedList(ctx, "listSharedFileSystems", sharedArgs{"name": name})
		if err != nil {
			return nil, err
		}
		fs, err = oneShared(result, "name", name)
	}
	if err != nil {
		return nil, err
	}
	if fs.text("state") != sharedReady || fs.text("volumeid") == "" || fs.text("virtualmachineid") == "" {
		return nil, fmt.Errorf("the Mold server: SharedFS %s is %s; waiting for VM and DATA. Check creation events and HA offering in Mold; retain this PVC", fs.text("id"), fs.text("state"))
	}
	volume, err := c.GetVolumeByID(ctx, fs.text("volumeid"))
	if err != nil {
		return nil, err
	}
	if volume.DiskOfferingID != req.DiskOfferingID || volume.Size != req.SizeGiB<<30 ||
		fs.text("serviceofferingid") != req.ServiceOfferingID {
		return nil, fmt.Errorf("%w: SharedFS requested offering or capacity differs from its receipt", ErrAlreadyExists)
	}

	return &SharedFSVolume{ID: fs.text("id"), BackingID: volume.ID, Protocol: req.Protocol, Size: volume.Size, ZoneID: cluster.text("zoneid")}, nil
}

func sharedDataName(clusterID, pvcID string) string {
	return "cks-pvc-data-" + strings.ReplaceAll(clusterID, "-", "") + "-" + strings.ReplaceAll(pvcID, "-", "")
}

func (c *client) createSharedDataVolume(ctx context.Context, req SharedFSRequest, cluster sharedReply) (*SharedFSVolume, error) {
	svc, err := c.sharedService(ctx, req.ExistingSharedFSID)
	if err != nil {
		// Mold deliberately returns the same authorization response for a
		// missing cluster/source approval and an invalid request signature.
		for _, code := range []string{"401", "403"} {
			if strings.Contains(err.Error(), "CloudStack API error "+code+" (") {
				return nil, fmt.Errorf("the Mold server: %s: check cluster/SharedFS pair in kubernetes.csi.sharedfs.approved.sources, network and CSI credentials", code)
			}
		}

		return nil, err
	}
	if svc.network != req.NetworkID {
		return nil, errors.New("existing SharedFS network differs from the requested Kubernetes network")
	}
	if svc.fs.text("state") != sharedReady {
		return nil, errors.New("the existing SharedFS is not ready in the requested network")
	}
	name := sharedDataName(cluster.text("id"), req.Name)
	zone := cluster.text("zoneid")
	read := func() (sharedReply, error) {
		rows, err := c.sharedList(ctx, sharedListVolumes, sharedArgs{"name": name, "zoneid": zone, "type": "DATADISK"})
		if err != nil {
			return nil, err
		}

		return oneShared(rows, "name", name)
	}
	vol, err := read()
	if errors.Is(err, ErrNotFound) {
		params := sharedArgs{"name": name, "zoneid": zone, "diskofferingid": req.DiskOfferingID, "size": req.SizeGiB}
		if err := c.sharedJob(ctx, "createVolume", params); err != nil {
			return nil, err
		}
		vol, err = read()
	}
	if err != nil {
		return nil, err
	}
	if vol.text("diskofferingid") != req.DiskOfferingID || vol.number("size") != req.SizeGiB<<30 || vol.text("zoneid") != zone ||
		(vol.text("virtualmachineid") != "" && vol.text("virtualmachineid") != svc.fs.text("virtualmachineid")) {
		return nil, ErrAlreadyExists
	}

	return &SharedFSVolume{ID: svc.fs.text("id"), BackingID: vol.text("id"), Protocol: req.Protocol, Size: vol.number("size"), ZoneID: zone}, nil
}

func (c *client) referencedSharedService(ctx context.Context, ref SharedFSReference) (*sharedService, error) {
	svc, err := c.sharedService(ctx, ref.ID)
	if err != nil {
		return nil, err
	}
	if ref.Mode == SharedFSNew {
		name := sharedName(c.clusterUUID, ref.PVCID, ref.Protocol)
		if svc.protocol != ref.Protocol || (c.clusterUUID != "" && svc.fs.text("name") != name) {
			return nil, ErrAlreadyExists
		}
		svc.dataID = svc.fs.text("volumeid")

		return svc, nil
	}

	backing, err := c.GetVolumeByID(ctx, ref.BackingID)
	if err != nil {
		return nil, err
	}
	if backing.VirtualMachineID != "" && backing.VirtualMachineID != svc.fs.text("virtualmachineid") {
		return nil, errors.New("the SharedFS DATA is attached to another VM")
	}
	if ref.Mode == SharedFSExisting && backing.VirtualMachineID != svc.fs.text("virtualmachineid") {
		return nil, errors.New("the existing PV DATA is not attached to the specified SharedFS")
	}
	if ref.Mode == SharedFSReuse {
		cluster, err := c.clusterForSharedFS(ctx, svc.network)
		if err != nil {
			return nil, err
		}
		svc.ownedDataName = sharedDataName(cluster.text("id"), ref.PVCID)
		if backing.Name != svc.ownedDataName {
			return nil, errors.New("the SharedFS DATA does not belong to this PVC")
		}
	}
	svc.protocol = ref.Protocol
	svc.dataID = ref.BackingID
	svc.mode = ref.Mode

	return svc, nil
}

type sharedService struct {
	vmState                     string
	dataID, mode, ownedDataName string
	fs, instance                sharedReply
	ip                          string
	protocol                    string
	network                     string
}

func (c *client) sharedService(ctx context.Context, id string) (*sharedService, error) {
	rows, err := c.sharedList(ctx, "listSharedFileSystems", sharedArgs{"id": id})
	if err != nil {
		return nil, err
	}
	fs, err := oneShared(rows, "id", id)
	if err != nil {
		return nil, err
	}
	instances, err := c.sharedList(ctx, "listStorageServiceInstances", sharedArgs{"name": fs.text("name")})
	if err != nil {
		return nil, err
	}
	instance, err := oneShared(instances, "virtualmachineid", fs.text("virtualmachineid"))
	if err != nil {
		return nil, err
	}
	vms, err := c.sharedList(ctx, "listVirtualMachines", sharedArgs{"id": fs.text("virtualmachineid")})
	if err != nil {
		return nil, err
	}
	vm, err := oneShared(vms, "id", fs.text("virtualmachineid"))
	if err != nil {
		return nil, err
	}
	nics := vm.rows("nic")
	if len(nics) != 1 {
		return nil, errors.New("the SharedFS service must have one storage NIC")
	}
	parts := strings.Split(fs.text("name"), "-")
	protocol := parts[len(parts)-1]

	return &sharedService{
		fs: fs, instance: instance, ip: nics[0].text("ipaddress"), vmState: vm.text("state"),
		protocol: protocol, network: nics[0].text("networkid"),
	}, nil
}

func (c *client) sharedNode(ctx context.Context, nodeID, network string) (string, error) {
	vms, err := c.sharedList(ctx, "listVirtualMachines", sharedArgs{"id": nodeID})
	if err != nil {
		return "", err
	}
	vm, err := oneShared(vms, "id", nodeID)
	if err != nil {
		return "", err
	}
	nic, err := oneShared(vm.rows("nic"), "networkid", network)
	if err != nil {
		return "", err
	}

	address, err := netip.ParseAddr(nic.text("ipaddress"))
	if err != nil || !address.Is4() || !address.IsGlobalUnicast() {
		return "", errors.New("SharedFS worker IPv4 address unavailable; verify its network before changing ACLs")
	}

	return address.String(), nil
}

func (c *client) ensureSharedProtocol(ctx context.Context, svc *sharedService) error {
	protocol := strings.ToUpper(svc.protocol)
	if svc.protocol == SharedFSNVMeOF {
		protocol = "NVME_OF"
	}
	instance := svc.instance.text("id")
	list, err := c.sharedList(ctx, "listStorageServiceProtocols", sharedArgs{"instanceid": instance})
	if err != nil {
		return err
	}
	enabled := false
	for _, listen := range list {
		if listen.text("protocol") != protocol || listen.text("enabled") != "true" {
			continue
		}
		enabled = true
		if svc.protocol != SharedFSSMB || smbServes(listen, svc.ip) {
			return nil
		}
	}
	if enabled {
		return fmt.Errorf("SharedFS %s: verify SMB listener and service IP on port 445 in Mold before retry; existing listeners unchanged", svc.fs.text("id"))
	}
	if svc.protocol == SharedFSNVMeOF {
		api := "prepareStorageServiceNvmeOfVm"
		if err := c.sharedJob(ctx, api, sharedArgs{"instanceid": instance, "engine": "KERNEL_NVMET", "transport": "tcp", "validateonly": true}); err != nil {
			return err
		}
	}
	api := sharedEnableProtocol
	params := sharedArgs{"instanceid": instance, "protocol": protocol}
	intent := sharedArgs{"api": api, "protocol": protocol}
	switch svc.protocol {
	case SharedFSNFS:
		params["protocolmode"] = "V4_ONLY"
	case SharedFSSMB:
		params["listenip"], intent["listenip"] = svc.ip, svc.ip
	}

	return c.sharedConfigure(ctx, instance, protocol, api, params, intent)
}

func (c *client) sharedClients(ctx context.Context, svc *sharedService) (string, error) {
	cluster, err := c.clusterForSharedFS(ctx, svc.network)
	if err != nil {
		return "", err
	}
	var ips []string
	for _, node := range cluster.rows("virtualmachines") {
		nic, err := oneShared(node.rows("nic"), "networkid", svc.network)
		if err == nil && nic.text("ipaddress") != "" {
			ips = append(ips, nic.text("ipaddress")+"/32")
		}
	}
	if len(ips) == 0 {
		return "", errors.New("no registered SharedFS clients")
	}
	sort.Strings(ips)

	return strings.Join(ips, ","), nil
}

// A wildcard configuration alone does not prove that the requested NIC is served.
func smbServes(listener sharedReply, ip string) bool {
	if ip == "" || listener.text("port") != "445" || listener.text("identitystatus") != "CONSISTENT" {
		return false
	}
	switch listener.text("runtimestate") {
	case sharedPreflightReady:
	case "COVERED":
		if listener.text("coveredbyid") == "" {
			return false
		}
	default:
		return false
	}
	for _, ep := range listener.rows("effectiveendpoints") {
		if ep.text("ipaddress") == ip && ep.text("port") == "445" {
			return true
		}
	}

	return false
}
