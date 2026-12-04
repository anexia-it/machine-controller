/*
Copyright 2020 The Machine Controller Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package anexia

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anexia/go-anxsdk"
	"github.com/anexia/go-anxsdk/paging"
	anxsdkcommon "github.com/anexia/go-anxsdk/v1/common"
	"github.com/anexia/go-anxsdk/v1/vsphere"
	"go.uber.org/zap"
	controllerutil "k8c.io/machine-controller/pkg/controller/util"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"

	"k8c.io/machine-controller/pkg/cloudprovider/common/ssh"
	cloudprovidererrors "k8c.io/machine-controller/pkg/cloudprovider/errors"
	"k8c.io/machine-controller/pkg/cloudprovider/instance"
	cloudprovidertypes "k8c.io/machine-controller/pkg/cloudprovider/types"
	"k8c.io/machine-controller/sdk/apis/cluster/common"
	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
	"k8c.io/machine-controller/sdk/providerconfig"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	invalidCredentialsMessage = "Request was rejected due to invalid credentials"

	// defaultCPUPerformanceType matches go-anxsdk NewDefinition default, used
	// when no cpuPerformanceType is configured.
	defaultCPUPerformanceType = vsphere.CPUPerformanceTypePerformance

	// defaultDiskType is the default disk performance type
	// when no diskPerformanceType is configured.
	defaultDiskType = vsphere.DiskTypeENT6
)

// these are variablels, so tests can speed up polling.
var (
	// provisioningPollInterval/pollTimeout are used when waiting for VM provisioning and
	// deprovisioning tasks to finish. The timeout is large on purpose: an
	// exceeded timeout surfaces as a transient error and the machine-controller
	// simply retries the whole operation.
	provisioningPollInterval = 10 * time.Second
	provisioningPollTimeout  = 15 * time.Minute

	// powerOnPollInterval/powerOnPollTimeout are used when waiting for a freshly
	// provisioned VM to report the poweredOn state.
	powerOnPollInterval = 10 * time.Second
	powerOnPollTimeout  = 1 * time.Minute
)

type provider struct{}

func (p *provider) Create(ctx context.Context, log *zap.SugaredLogger, machine *clusterv1alpha1.Machine, data *cloudprovidertypes.ProviderData, userdata string) (instance instance.Instance, retErr error) {
	status := getProviderStatus(log, machine)
	log.Debugw("Machine status", "status", status)

	config, providerCfg, err := p.getConfig(ctx, log, machine.Spec.ProviderSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to get provider config: %w", err)
	}

	reconcileCtx := reconcileContext{
		Status:         &status,
		UserData:       userdata,
		Config:         *config,
		ProviderData:   data,
		ProviderConfig: providerCfg,
		Machine:        machine,
	}

	sdkClient := getSDKClient(&machine.Name)

	// A VM with this hostname may already exist (e.g. an interrupted previous
	// provisioning attempt left it behind) - get() finds it by instance ID or
	// by name and adopts it instead of provisioning a duplicate. When no VM is
	// found, ErrInstanceNotFound is returned and we provision a fresh one.
	if inst, err := p.get(ctx, log, machine, data); err == nil {
		return inst, nil
	} else if !cloudprovidererrors.IsNotFound(err) {
		return nil, err
	}

	// make sure status is reflected in Machine Object
	defer func() {
		// if error occurs during updating the machine object don't override the original error
		retErr = errors.Join(retErr, updateMachineStatus(machine, status, data.Update))
	}()

	// provision the VM and wait until it is fully provisioned
	instanceID, err := provisionVM(ctx, reconcileCtx, log, sdkClient)
	if err != nil {
		return nil, wrapAnexiaError(err, "failed waiting for vm provisioning")
	}

	// Tagging is best-effort here: the VM is already provisioned and the
	// machine can join the cluster. A failure is not fatal and leaves
	// VMTagged false, so get() re-applies the idempotent tags on a later
	// reconcile.
	if err := p.tagMachineInEngine(ctx, sdkClient, instanceID, machine, data.Client); err != nil {
		log.Warnw("failed to tag VM in engine, continuing", "instanceID", instanceID, "error", err)
	} else {
		status.EngineTagged = true
	}

	status.InstanceID = instanceID
	status.ProvisioningID = ""
	now := metav1.Now()
	status.ProvisioningDone = &now

	log.Infow("VM provisioned successfully", "instanceID", instanceID)

	info, err := waitForPoweredOn(ctx, log, sdkClient, instanceID)
	if err != nil {
		return nil, err
	}

	return &anexiaInstance{info: info}, nil
}

// waitForPoweredOn blocks until the VM reports the poweredOn state - this is
// usually the case on the first Info().Get call, but occasionally the engine
// needs a moment to power the machine on after provisioning. It waits at most
// powerOnPollTimeout, otherwise a transient error is returned so the
// machine-controller retries and get() adopts the already created VM.
func waitForPoweredOn(ctx context.Context, log *zap.SugaredLogger, sdkClient anxsdk.ClientAPI, instanceID string) (*vsphere.InfoGetResponse, error) {
	var info vsphere.InfoGetResponse
	if err := wait.PollUntilContextTimeout(ctx, powerOnPollInterval, powerOnPollTimeout, false, func(ctx context.Context) (bool, error) {
		current, err := sdkClient.V1().VSphere().Info().Get(ctx, instanceID)
		if err != nil {
			// transient API hiccup while polling - keep waiting
			log.Infow("failed getting machine info, retrying", "instanceID", instanceID, "error", err)
			return false, nil
		}
		info = current

		if info.Status == vsphere.PowerStatePoweredOn {
			return true, nil
		}

		log.Infow("waiting for machine to be powered on", "instanceID", instanceID, "status", info.Status)
		return false, nil
	}); err != nil {
		return nil, wrapAnexiaError(err, "failed waiting for machine to be powered on")
	}

	return &info, nil
}

// provisionVM reserves the required IPs, sends the provisioning request and
// blocks until the engine reports the VM as fully provisioned. It returns the
// identifier of the newly created VM.
func provisionVM(ctx context.Context, reconcileContext reconcileContext, log *zap.SugaredLogger, sdkClient anxsdk.ClientAPI) (string, error) {
	status := reconcileContext.Status

	log.Info("Starting to provision VM")

	config := reconcileContext.Config
	networkInterfaces, err := networkInterfacesForProvisioning(ctx, reconcileContext, log, sdkClient.V1().Ipam().Addresses())
	if err != nil {
		return "", fmt.Errorf("error generating network config for machine: %w", err)
	}

	request := vsphere.ProvisioningRequest{
		Hostname:           reconcileContext.Machine.Name,
		MemoryMB:           new(config.Memory),
		CPUs:               new(config.CPUs),
		DiskGB:             new(config.DiskSize),
		DiskType:           new(vsphere.DiskType(config.DiskPerformanceType)),
		CPUPerformanceType: new(vsphere.CPUPerformanceType(config.CPUPerformanceType)),
		Network:            networkInterfaces,
	}

	if config.AvailabilityZone != "" {
		request.AvailabilityZone = new(config.AvailabilityZone)
	}

	for _, disk := range config.Disks {
		request.AdditionalDisks = append(request.AdditionalDisks, vsphere.ProvisioningRequestAdditionalDisk{
			GB:   disk.Size,
			Type: disk.PerformanceType,
		})
	}

	request.Script = new(base64.StdEncoding.EncodeToString([]byte(reconcileContext.UserData)))

	providerCfg := reconcileContext.ProviderConfig
	if providerCfg.Network != nil {
		for index, dnsServer := range providerCfg.Network.DNS.Servers {
			switch index {
			case 0:
				request.DNS1 = new(dnsServer)
			case 1:
				request.DNS2 = new(dnsServer)
			case 2:
				request.DNS3 = new(dnsServer)
			case 3:
				request.DNS4 = new(dnsServer)
			}
		}
	}

	if len(config.SSHPublicKeys) > 0 {
		// use provided SSH public key(s) if specified
		request.SSH = new(strings.Join(config.SSHPublicKeys, "\n"))
	} else {
		// We generate a fresh SSH key but will never actually use it - we just want a valid public key to disable password authentication for our fresh VM.
		sshKey, err := ssh.NewKey()
		if err != nil {
			return "", newError(common.CreateMachineError, "failed to generate ssh key: %v", err)
		}
		request.SSH = new(sshKey.PublicKey)
	}

	provisionResponse, provisionErr := sdkClient.V1().VSphere().Provisioning().ProvisionTemplate(ctx, config.LocationID, config.TemplateID, request)
	if provisionErr != nil {
		// errors.Join (not kerrors.NewAggregate) so that errors.As still
		// finds the TerminalError - aggregate implements Is but not As.
		return "", errors.Join(
			wrapRequestError(provisionErr, "instance provisioning failed"),
			updateMachineStatus(reconcileContext.Machine, *status, reconcileContext.ProviderData.Update),
		)
	}

	status.ProvisioningID = provisionResponse.TaskIdentifier
	now := metav1.Now()
	status.ProvisioningStart = &now

	// persist the provisioning task before blocking on it, so a controller
	// restart does not lose track of the in-flight provisioning
	if err := updateMachineStatus(reconcileContext.Machine, *status, reconcileContext.ProviderData.Update); err != nil {
		return "", err
	}

	log.Infow("Provisioning request accepted, waiting for completion", "provisioningID", provisionResponse.TaskIdentifier)

	return waitForProvisioning(ctx, log, sdkClient, provisionResponse.TaskIdentifier)
}

// waitForProvisioning blocks until the provisioning task with the given
// identifier reports Success. Failed/Cancelled tasks return a transient error
// so the machine-controller can provision a fresh VM. On success the identifier
// of the created VM is returned.
func waitForProvisioning(ctx context.Context, log *zap.SugaredLogger, sdkClient anxsdk.ClientAPI, taskIdentifier string) (string, error) {
	provisioningAPI := sdkClient.V1().VSphere().Provisioning()

	var instanceID string
	err := wait.PollUntilContextTimeout(ctx, provisioningPollInterval, provisioningPollTimeout, false, func(ctx context.Context) (bool, error) {
		progress, err := provisioningAPI.GetProvisioningProgress(ctx, taskIdentifier)
		if err != nil {
			// transient API hiccup while polling - keep waiting
			log.Infow("failed to fetch provisioning progress, retrying", "provisioningID", taskIdentifier, "error", err)
			return false, nil
		}

		switch progress.Status {
		// First, check whether the request is successful. We have to do this ahead of the error checking,
		// because the errors field does not seem to get cleared if the same provisioning task was successful
		// in the next run.
		//
		// See also: VSD-1473
		case vsphere.ProvisioningStatusSuccess:
			instanceID = progress.VMIdentifier
			return true, nil
		case vsphere.ProvisioningStatusInProgress:
			return false, nil
		case vsphere.ProvisioningStatusFailed:
			return false, fmt.Errorf("vm provisioning had errors: %s", strings.Join(progress.Errors, ","))
		case vsphere.ProvisioningStatusCancelled:
			return false, fmt.Errorf("vm provisioning was cancelled: %s", strings.Join(progress.Errors, ","))
		default:
			// treat anything unknown (e.g. queued) as still in progress - in a
			// blocking Create an immediate error would just be retried into a
			// duplicate VM, so keep waiting until the timeout instead
			log.Warnw("unexpected provisioning status, keeping waiting", "provisioningID", taskIdentifier, "status", progress.Status)
			return false, nil
		}
	})
	if err != nil {
		return "", fmt.Errorf("vm provisioning timed out: %w", err)
	}

	return instanceID, nil
}

func (p *provider) getConfig(ctx context.Context, log *zap.SugaredLogger, provSpec clusterv1alpha1.ProviderSpec) (*resolvedConfig, *providerconfig.Config, error) {
	pconfig, err := providerconfig.GetConfig(provSpec)
	if err != nil {
		return nil, nil, err
	}

	if pconfig.OperatingSystemSpec.Raw == nil {
		return nil, nil, errors.New("operatingSystemSpec in the MachineDeployment cannot be empty")
	}

	rawConfig, err := anxtypes.GetConfig(*pconfig)
	if err != nil {
		return nil, nil, fmt.Errorf("error parsing provider config: %w", err)
	}

	resolvedConfig, err := resolveConfig(ctx, log, *rawConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("error resolving config: %w", err)
	}

	resolvedConfig.SSHPublicKeys = pconfig.SSHPublicKeys

	return resolvedConfig, pconfig, nil
}

// New returns an Anexia provider.
func New(_ providerconfig.ConfigVarResolver) cloudprovidertypes.Provider {
	return &provider{}
}

// AddDefaults adds omitted optional values to the given MachineSpec.
func (p *provider) AddDefaults(_ *zap.SugaredLogger, spec clusterv1alpha1.MachineSpec) (clusterv1alpha1.MachineSpec, error) {
	return spec, nil
}

// Validate returns success or failure based according to its ProviderSpec.
func (p *provider) Validate(ctx context.Context, log *zap.SugaredLogger, machinespec clusterv1alpha1.MachineSpec) error {
	config, _, err := p.getConfig(ctx, log, machinespec.ProviderSpec)
	if err != nil {
		return fmt.Errorf("failed to parse config: %w", err)
	}

	errs := make([]error, 0)
	if config.CPUs == 0 {
		errs = append(errs, errors.New("cpu count is missing"))
	}

	if config.CPUPerformanceType != "" {
		if _, parseErr := vsphere.ParseCPUPerformanceType(config.CPUPerformanceType); parseErr != nil {
			errs = append(errs, fmt.Errorf("cpu performance type is invalid: %w", parseErr))
		}
	}

	if config.DiskSize == 0 {
		errs = append(errs, errors.New("disk size is missing"))
	}

	if config.DiskPerformanceType != "" {
		if _, parseErr := vsphere.ParseDiskType(config.DiskPerformanceType); parseErr != nil {
			errs = append(errs, fmt.Errorf("disk performance type is invalid: %w", parseErr))
		}
	}

	for i, disk := range config.Disks {
		if disk.Size == 0 {
			errs = append(errs, fmt.Errorf("disk size for disk %d is missing", i))
		}
		if _, parseErr := vsphere.ParseDiskType(disk.PerformanceType); parseErr != nil {
			errs = append(errs, fmt.Errorf("disk performance type for disk %d is invalid: %w", i, parseErr))
		}
	}

	if config.Memory == 0 {
		errs = append(errs, errors.New("memory size is missing"))
	}

	if config.LocationID == "" {
		errs = append(errs, errors.New("location id is missing"))
	}

	if config.TemplateID == "" {
		errs = append(errs, errors.New("no valid template configured"))
	}

	if len(config.Networks) == 0 {
		errs = append(errs, errors.New("no networks configured"))
	} else {
		atLeastOneAddressSourceConfigured := false
		for _, network := range config.Networks {
			if len(network.Prefixes) > 0 {
				atLeastOneAddressSourceConfigured = true
				break
			}
		}
		if !atLeastOneAddressSourceConfigured {
			errs = append(errs, errors.New("none of the configured networks define an address source, cannot create Machines without any IP"))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

// Get returns the instance belonging to the given machine.
func (p *provider) Get(ctx context.Context, log *zap.SugaredLogger, machine *clusterv1alpha1.Machine, data *cloudprovidertypes.ProviderData) (instance.Instance, error) {
	return p.get(ctx, log, machine, data)
}

// get looks up the instance belonging to the given machine. It prefers the
// instance ID stored in the machine status and falls back to searching the
// engine by the machine name. When the VM is found by name the instance ID is
// persisted back into the status so later lookups can use it directly. It also
// (re-)applies the engine tags while the machine is not yet marked VMTagged.
func (p *provider) get(ctx context.Context, log *zap.SugaredLogger, machine *clusterv1alpha1.Machine, data *cloudprovidertypes.ProviderData) (*anexiaInstance, error) {
	sdkClient := getSDKClient(&machine.Name)

	status := getProviderStatus(log, machine)

	identifier := status.InstanceID
	if identifier == "" {
		results, err := sdkClient.V1().VSphere().Search().ByName(ctx, paging.DefaultParams(), vsphere.SearchByNameParams{Name: "%-" + machine.Name})
		if err != nil {
			return nil, wrapAnexiaError(err, "failed to search for VM by name")
		}
		if len(results.Data) == 0 {
			return nil, cloudprovidererrors.ErrInstanceNotFound
		}
		if len(results.Data) > 1 {
			return nil, fmt.Errorf("found %d VMs matching name %q, expected exactly one", len(results.Data), machine.Name)
		}
		identifier = results.Data[0].Identifier

		// persist the found instance ID so later lookups do not have to search again
		status.InstanceID = identifier
		if err := updateMachineStatus(machine, status, data.Update); err != nil {
			log.Errorw("failed to persist instance ID in status", "instanceID", identifier, "error", err)
		}
	}

	info, err := sdkClient.V1().VSphere().Info().Get(ctx, identifier)
	if err != nil {
		if anxsdkcommon.IsNotFoundError(err) {
			return nil, cloudprovidererrors.ErrInstanceNotFound
		}
		return nil, wrapAnexiaError(err, "failed getting machine info")
	}

	if !status.EngineTagged {
		// Tagging is idempotent, so retry it here until it sticks. This also
		// covers VMs that were adopted or whose Create-time tagging failed.
		if err := p.tagMachineInEngine(ctx, sdkClient, identifier, machine, data.Client); err != nil {
			log.Warnw("failed to tag VM in engine, continuing", "instanceID", identifier, "error", err)
		} else {
			status.EngineTagged = true
			if err := updateMachineStatus(machine, status, data.Update); err != nil {
				log.Errorw("failed to persist VMTagged in status", "instanceID", identifier, "error", err)
			}
		}
	}

	return &anexiaInstance{info: &info}, nil
}

func (p *provider) tagMachineInEngine(ctx context.Context, sdkClient anxsdk.ClientAPI, instanceID string, machine *clusterv1alpha1.Machine, kubeClient ctrlruntimeclient.Client) error {
	const (
		akeNodepoolLabelKey      = "ake-nodepool"
		nodepoolEngineIDLabelKey = "ake.k8s.anx.io/nodepool-engine-id"
	)

	err := sdkClient.V1().Core().Resources().AssignTag(ctx, instanceID, "k8s")
	if err != nil && !anxsdkcommon.IsErrorWithStatusCode(err, http.StatusUnprocessableEntity) {
		return fmt.Errorf("failed to tag VM in engine: %w", err)
	}
	err = sdkClient.V1().Core().Resources().AssignTag(ctx, instanceID, "k8s-worker")
	if err != nil && !anxsdkcommon.IsErrorWithStatusCode(err, http.StatusUnprocessableEntity) {
		return fmt.Errorf("failed to tag VM in engine: %w", err)
	}

	// resolve machine deployment
	refMDName, _, err := controllerutil.GetMachineDeploymentNameAndRevisionForMachine(ctx, machine, kubeClient)
	if err != nil {
		return fmt.Errorf("failed to get referenced machine deployment name: %w", err)
	}

	// prefer the annotation on the MachineDeployment
	var md clusterv1alpha1.MachineDeployment
	err = kubeClient.Get(ctx, ctrlruntimeclient.ObjectKey{Name: refMDName, Namespace: machine.Namespace}, &md)
	if err != nil {
		return fmt.Errorf("failed to load referenced machine deployment: %w", err)
	}

	npID, found := md.Labels[nodepoolEngineIDLabelKey]
	if !found {
		// fallback to the deprecated way
		npID, found = machine.Labels[akeNodepoolLabelKey]
	}

	if found {
		// tag the vm with the found
		err = sdkClient.V1().Core().Resources().AssignTag(ctx, instanceID, "k8s-nodepool:"+npID)
		if err != nil && !anxsdkcommon.IsErrorWithStatusCode(err, http.StatusUnprocessableEntity) {
			return fmt.Errorf("failed to tag VM in engine: %w", err)
		}
	}

	return nil
}

// Cleanup deprovisions the VM and waits until it is gone from the engine.
func (p *provider) Cleanup(ctx context.Context, log *zap.SugaredLogger, machine *clusterv1alpha1.Machine, data *cloudprovidertypes.ProviderData) (isDeleted bool, retErr error) {
	// There is no VM in the engine (anymore) -> nothing left to do.
	inst, err := p.get(ctx, log, machine, data)
	if err != nil {
		if cloudprovidererrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	status := getProviderStatus(log, machine)

	// make sure status is reflected in Machine Object
	defer func() {
		// if error occurs during updating the machine object don't override the original error
		retErr = errors.Join(retErr, updateMachineStatus(machine, status, data.Update))
	}()

	now := metav1.Now()
	status.DeprovisioningStart = &now

	deleteCtx, cancel := context.WithTimeout(ctx, anxtypes.DeleteRequestTimeout)
	defer cancel()

	provisioningClient := getSDKClient(&machine.Name).V1().VSphere().Provisioning()
	response, err := provisioningClient.Deprovision(deleteCtx, inst.ID(), false)
	if err != nil {
		// The VM is already gone, so we are done.
		if anxsdkcommon.IsNotFoundError(err) {
			return true, nil
		}
		return false, wrapRequestError(err, "failed to delete machine")
	}
	status.DeprovisioningID = response.Identifier

	log.Infow("Deprovisioning request accepted, waiting for completion", "instanceID", inst.ID(), "deprovisioningID", response.Identifier)

	if err := waitForDeletion(ctx, log, provisioningClient, response.Identifier); err != nil {
		return false, err
	}

	log.Infow("VM deprovisioned successfully", "instanceID", inst.ID())

	return true, nil
}

// waitForDeletion blocks until the deprovisioning task with the given
// identifier finished. Any failure surfaces as an error so the
// machine-controller retries Cleanup.
func waitForDeletion(ctx context.Context, log *zap.SugaredLogger, provisioningAPI vsphere.ProvisioningAPI, taskIdentifier string) error {
	err := wait.PollUntilContextTimeout(ctx, provisioningPollInterval, provisioningPollTimeout, false, func(ctx context.Context) (bool, error) {
		progress, err := provisioningAPI.GetProvisioningProgress(ctx, taskIdentifier)
		if err != nil {
			// transient API hiccup while polling - keep waiting
			log.Infow("failed to fetch deprovisioning progress, retrying", "deprovisioningID", taskIdentifier, "error", err)
			return false, nil
		}

		switch progress.Status {
		case vsphere.ProvisioningStatusSuccess:
			return true, nil
		case vsphere.ProvisioningStatusInProgress:
			return false, nil
		case vsphere.ProvisioningStatusCancelled,
			vsphere.ProvisioningStatusFailed:
			taskErrors, _ := json.Marshal(progress.Errors)
			return false, fmt.Errorf("task failed with: %s", taskErrors)
		default:
			// keep waiting - the engine may report queued/unknown states while
			// the VM is being removed; an error here would just be retried
			log.Warnw("unexpected deprovisioning status, keeping waiting", "deprovisioningID", taskIdentifier, "status", progress.Status)
			return false, nil
		}
	})
	if err != nil {
		return err
	}

	return nil
}

func (p *provider) MigrateUID(_ context.Context, _ *zap.SugaredLogger, _ *clusterv1alpha1.Machine, _ k8stypes.UID) error {
	return nil
}

func (p *provider) MachineMetricsLabels(_ *clusterv1alpha1.Machine) (map[string]string, error) {
	return map[string]string{}, nil
}

func (p *provider) SetMetricsForMachines(_ clusterv1alpha1.MachineList) error {
	return nil
}

// getProviderStatus decodes the Anexia ProviderStatus from the Machine object.
// On a decode failure it returns a fresh, empty status - the machine lookup is
// not based on the status, so an unreadable status must not block the flow.
func getProviderStatus(log *zap.SugaredLogger, machine *clusterv1alpha1.Machine) anxtypes.ProviderStatus {
	var providerStatus anxtypes.ProviderStatus
	status := machine.Status.ProviderStatus
	if status != nil && status.Raw != nil {
		if err := json.Unmarshal(status.Raw, &providerStatus); err != nil {
			log.Errorw("Failed to parse status from machine object", "error", err)
			return anxtypes.ProviderStatus{}
		}
	}
	return providerStatus
}

// newError creates a terminal error matching to the provider interface.
func newError(reason common.MachineStatusError, msg string, args ...any) error {
	return cloudprovidererrors.TerminalError{
		Reason:  reason,
		Message: fmt.Sprintf(msg, args...),
	}
}

// updateMachineStatus tries to update the machine status by any means
// an error will lead to a panic.
func updateMachineStatus(machine *clusterv1alpha1.Machine, status anxtypes.ProviderStatus, updater cloudprovidertypes.MachineUpdater) error {
	rawStatus, err := json.Marshal(status)
	if err != nil {
		return err
	}
	err = updater(machine, func(machine *clusterv1alpha1.Machine) {
		machine.Status.ProviderStatus = &runtime.RawExtension{
			Raw: rawStatus,
		}
	})

	if err != nil {
		return err
	}

	return nil
}

func wrapAnexiaError(err error, msg string) error {
	if sdkError, ok := errors.AsType[*anxsdkcommon.APIError](err); ok {
		if sdkError.StatusCode == http.StatusForbidden || sdkError.StatusCode == http.StatusUnauthorized {
			return cloudprovidererrors.TerminalError{
				Reason:  common.InvalidConfigurationMachineError,
				Message: invalidCredentialsMessage,
			}
		}

		if sdkError.StatusCode == http.StatusNotFound {
			return cloudprovidererrors.ErrInstanceNotFound
		}
	}

	return fmt.Errorf("%s: %w", msg, err)
}

// wrapRequestError classifies errors from the provisioning/deprovisioning
// requests and IP reservation. Unlike wrapAnexiaError, a 404 here means a
// configuration problem (e.g. template or location not found), not a missing
// instance. 401/403 -> invalid credentials (terminal), 404 -> invalid
// configuration (terminal), anything else stays transient so the
// machine-controller can retry the operation.
func wrapRequestError(err error, msg string) error {
	if sdkError, ok := errors.AsType[*anxsdkcommon.APIError](err); ok {
		if sdkError.StatusCode == http.StatusForbidden || sdkError.StatusCode == http.StatusUnauthorized {
			return cloudprovidererrors.TerminalError{
				Reason:  common.InvalidConfigurationMachineError,
				Message: invalidCredentialsMessage,
			}
		}

		if sdkError.StatusCode == http.StatusNotFound {
			return cloudprovidererrors.TerminalError{
				Reason:  common.InvalidConfigurationMachineError,
				Message: fmt.Sprintf("%s: %v", msg, err),
			}
		}
	}

	return fmt.Errorf("%s: %w", msg, err)
}
