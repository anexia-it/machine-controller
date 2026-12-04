/*
Copyright 2026 The Machine Controller Authors.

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
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	anxsdkfake "github.com/anexia/go-anxsdk/fake"
	"github.com/anexia/go-anxsdk/paging"
	anxsdkcommon "github.com/anexia/go-anxsdk/v1/common"
	"github.com/anexia/go-anxsdk/v1/ipam"
	"github.com/anexia/go-anxsdk/v1/vsphere"
	"go.uber.org/zap"

	cloudprovidererrors "k8c.io/machine-controller/pkg/cloudprovider/errors"
	"k8c.io/machine-controller/pkg/cloudprovider/instance"
	cloudprovidertypes "k8c.io/machine-controller/pkg/cloudprovider/types"
	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"

	"k8s.io/apimachinery/pkg/runtime"
)

func setProviderStatus(t *testing.T, machine *clusterv1alpha1.Machine, status anxtypes.ProviderStatus) {
	t.Helper()

	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshalling provider status: %v", err)
	}
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: raw}
}

func TestCreateProvisionsVM(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturnsOnCall(0, vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusInProgress,
	}, nil)
	client.Provisioning().GetProvisioningProgressReturnsOnCall(1, vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusSuccess,
		VMIdentifier:   testInstanceID,
	}, nil)
	client.Resources().AssignTagReturns(nil)
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
		Network: []vsphere.InfoGetResponseNetwork{
			{IPsv4: []string{testPublicIPv4}},
		},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	inst, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "#!/usr/bin/bash\necho asdf")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if inst.ID() != testInstanceID {
		t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
	}
	if inst.Name() != testMachineName {
		t.Errorf("expected instance name %q, got %q", testMachineName, inst.Name())
	}
	if _, found := inst.Addresses()[testPublicIPv4]; !found {
		t.Errorf("expected instance addresses to contain %q, got %v", testPublicIPv4, inst.Addresses())
	}

	status := machineStatus(t, data)
	if status.InstanceID != testInstanceID {
		t.Errorf("expected InstanceID to be persisted, got %q", status.InstanceID)
	}
	if status.ProvisioningID != "" {
		t.Errorf("expected ProvisioningID to be cleared, got %q", status.ProvisioningID)
	}
	if status.ProvisioningStart == nil {
		t.Error("expected ProvisioningStart to be written")
	}
	if status.ProvisioningDone == nil {
		t.Error("expected ProvisioningDone to be written")
	}
	if !status.EngineTagged {
		t.Error("expected VMTagged to be written after tagging")
	}

	// the machine must be tagged in the engine
	if client.Resources().AssignTagCallCount() != 3 {
		t.Errorf("expected the VM to be tagged 3 times, got %d", client.Resources().AssignTagCallCount())
	}
}

func TestCreateWaitsForPoweredOn(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusSuccess,
		VMIdentifier:   testInstanceID,
	}, nil)
	client.Resources().AssignTagReturns(nil)
	// the engine needs a couple of polls before the VM reports poweredOn
	client.Info().GetReturnsOnCall(0, vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOff,
	}, nil)
	client.Info().GetReturnsOnCall(1, vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOff,
	}, nil)
	client.Info().GetReturnsOnCall(2, vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
		Network: []vsphere.InfoGetResponseNetwork{
			{IPsv4: []string{testPublicIPv4}},
		},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	inst, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "#!/usr/bin/bash\necho asdf")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if inst.ID() != testInstanceID {
		t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
	}
	if inst.Status() != instance.StatusRunning {
		t.Errorf("expected instance status %q, got %q", instance.StatusRunning, inst.Status())
	}
}

func TestCreateAdoptsExistingVM(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{
		Data: []vsphere.SearchResult{{Identifier: testInstanceID, Name: testMachineName}},
	}, nil)
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
		Network: []vsphere.InfoGetResponseNetwork{
			{IPsv4: []string{testPublicIPv4}},
		},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	inst, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inst.ID() != testInstanceID {
		t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
	}

	// the existing VM must be adopted instead of provisioning a duplicate
	if client.Provisioning().ProvisionTemplateCallCount() != 0 {
		t.Error("expected no provisioning request when the VM already exists")
	}

	// the adopted instance ID must be persisted into the status
	if status := machineStatus(t, data); status.InstanceID != testInstanceID {
		t.Errorf("expected InstanceID to be persisted, got %q", status.InstanceID)
	}
}

func TestCreateProvisioningFailed(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusFailed,
		Errors:         []string{"no capacity"},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	_, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected an error for a failed provisioning task")
	}
	if !strings.Contains(err.Error(), "no capacity") {
		t.Errorf("error should carry the API's reason, got %q", err.Error())
	}
	// a failed provisioning must be retryable so the machine is re-provisioned
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}
}

func TestCreateProvisioningCancelled(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusCancelled,
		Errors:         []string{"cancelled by operator"},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	_, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected an error for a cancelled provisioning task")
	}
	if !strings.Contains(err.Error(), "cancelled by operator") {
		t.Errorf("error should carry the API's reason, got %q", err.Error())
	}
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}
}

func TestCreateProvisioningTimeout(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusInProgress,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := p.Create(ctx, zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}
}

func TestCreateProvisioningUnknownStatusWaits(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	// an unexpected status must be treated like "in progress": keep waiting
	// until the timeout instead of failing immediately
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         "something-new",
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := p.Create(ctx, zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}
}

func TestCreateProvisionRequestFails(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{}, errors.New("engine exploded"))

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	_, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected an error when the provisioning request fails")
	}
	if !strings.Contains(err.Error(), "engine exploded") {
		t.Errorf("error should carry the API failure, got %q", err.Error())
	}
	// a transient provisioning request failure must be retryable, not terminal
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}
}

func TestCreateProvisionRequestInvalidCredentials(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{}, &anxsdkcommon.APIError{StatusCode: http.StatusForbidden})

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	_, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err == nil {
		t.Fatal("expected an error when the provisioning request is rejected")
	}
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); !ok {
		t.Fatalf("expected a terminal error, got %v", err)
	}
	if !strings.Contains(err.Error(), "invalid credentials") {
		t.Errorf("expected the invalid-credentials message, got %q", err.Error())
	}
}

func TestGetUsesStoredInstanceID(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	inst, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inst.ID() != testInstanceID {
		t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
	}
	if client.Search().ByNameCallCount() != 0 {
		t.Error("expected no search when the instance ID is stored in the status")
	}
}

func TestGetFallsBackToNameSearch(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{
		Data: []vsphere.SearchResult{{Identifier: testInstanceID, Name: testMachineName}},
	}, nil)
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
	}, nil)

	p, machine, data := newTestProvider(t, client)

	inst, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inst.ID() != testInstanceID {
		t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
	}
	if client.Search().ByNameCallCount() != 1 {
		t.Fatalf("expected exactly one search, got %d", client.Search().ByNameCallCount())
	}
	args := client.Search().ByNameArgs()
	if len(args) != 1 {
		t.Fatalf("expected exactly one search, got %d", len(args))
	}
	if pattern := args[0].Arg3.Name; pattern != "%-"+testMachineName {
		t.Errorf("expected search pattern %q, got %q", "%-"+testMachineName, pattern)
	}

	// the found instance ID must be persisted back into the status
	if status := machineStatus(t, data); status.InstanceID != testInstanceID {
		t.Errorf("expected InstanceID to be persisted, got %q", status.InstanceID)
	}
}

func TestGetPersistsFoundInstanceID(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{
		Data: []vsphere.SearchResult{{Identifier: testInstanceID, Name: testMachineName}},
	}, nil)
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
	}, nil)

	p, machine, data := newTestProvider(t, client)

	for i := 0; i < 2; i++ {
		inst, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if inst.ID() != testInstanceID {
			t.Errorf("expected instance ID %q, got %q", testInstanceID, inst.ID())
		}
	}

	// after the first lookup found and persisted the instance ID, later lookups
	// must use the stored ID instead of searching again
	if client.Search().ByNameCallCount() != 1 {
		t.Errorf("expected exactly one search, got %d", client.Search().ByNameCallCount())
	}
}

func TestGetNotFound(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{}, nil)

	p, machine, data := newTestProvider(t, client)

	_, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
	if !cloudprovidererrors.IsNotFound(err) {
		t.Errorf("expected ErrInstanceNotFound, got %v", err)
	}
}

func TestGetStoredIDGone(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{}, &anxsdkcommon.APIError{StatusCode: http.StatusNotFound})

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	_, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
	if !cloudprovidererrors.IsNotFound(err) {
		t.Errorf("expected ErrInstanceNotFound, got %v", err)
	}
}

func TestCleanupVMNotFound(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{}, nil)

	p, machine, data := newTestProvider(t, client)

	deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Error("expected Cleanup to report the machine as deleted when the VM is gone")
	}
}

func TestCleanupVMGoneWithStoredID(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{}, &anxsdkcommon.APIError{StatusCode: http.StatusNotFound})

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Error("expected Cleanup to report the machine as deleted when the VM is gone")
	}
}

func TestCleanupDeprovisionSuccess(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{Identifier: testInstanceID, Status: vsphere.PowerStatePoweredOn}, nil)
	client.Provisioning().DeprovisionReturns(vsphere.DeprovisioningResponse{Identifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturnsOnCall(0, vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusInProgress,
	}, nil)
	client.Provisioning().GetProvisioningProgressReturnsOnCall(1, vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusSuccess,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Error("expected Cleanup to report the machine as deleted after deprovisioning finished")
	}
	if id := client.Provisioning().DeprovisionArgs()[0].Arg2; id != testInstanceID {
		t.Errorf("expected deprovision of %q, got %q", testInstanceID, id)
	}

	status := machineStatus(t, data)
	if status.DeprovisioningStart == nil {
		t.Error("expected DeprovisioningStart to be written")
	}
	if status.DeprovisioningID != testTaskID {
		t.Errorf("expected DeprovisioningID to be persisted, got %q", status.DeprovisioningID)
	}
}

func TestCleanupDeprovisionAlreadyGone(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{Identifier: testInstanceID, Status: vsphere.PowerStatePoweredOn}, nil)
	client.Provisioning().DeprovisionReturns(vsphere.DeprovisioningResponse{}, &anxsdkcommon.APIError{StatusCode: http.StatusNotFound})

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !deleted {
		t.Error("expected Cleanup to report the machine as deleted when deprovisioning returns 404")
	}
}

func TestCleanupDeprovisionFailed(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{Identifier: testInstanceID, Status: vsphere.PowerStatePoweredOn}, nil)
	client.Provisioning().DeprovisionReturns(vsphere.DeprovisioningResponse{Identifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusFailed,
		Errors:         []string{"could not delete"},
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err == nil {
		t.Fatal("expected a failed deprovisioning task to be reported")
	}
	if deleted {
		t.Error("expected Cleanup to not report the machine as deleted")
	}
	if !strings.Contains(err.Error(), "could not delete") {
		t.Errorf("error should carry the API's reason, got %q", err.Error())
	}
}

func TestGetSearchReturnsMultipleVMs(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Search().ByNameReturns(paging.PagedResponse[vsphere.SearchResult]{
		Data: []vsphere.SearchResult{
			{Identifier: testInstanceID, Name: testMachineName},
			{Identifier: "OTHER-INSTANCE", Name: "other-" + testMachineName},
		},
	}, nil)

	p, machine, data := newTestProvider(t, client)

	_, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
	if err == nil {
		t.Fatal("expected an error when the name search matches multiple VMs")
	}
	if !strings.Contains(err.Error(), "expected exactly one") {
		t.Errorf("expected the multi-match error, got %q", err.Error())
	}
}

func TestCreateInfoGetFailsAfterProvision(t *testing.T) {
	setFastPolling(t)

	// shrink the power-on timeout so the timeout path below is quick
	origTimeout := powerOnPollTimeout
	powerOnPollTimeout = 50 * time.Millisecond
	t.Cleanup(func() { powerOnPollTimeout = origTimeout })

	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusSuccess,
		VMIdentifier:   testInstanceID,
	}, nil)
	client.Resources().AssignTagReturns(nil)
	// Info().Get keeps failing (VM not yet visible), so Create times out while
	// waiting for the poweredOn state.
	client.Info().GetCalls(func(context.Context, string) (vsphere.InfoGetResponse, error) {
		return vsphere.InfoGetResponse{}, errors.New("vm not visible yet")
	})

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)

	log := zap.NewNop().Sugar()

	// the persistent Info().Get failure makes Create time out...
	_, err := p.Create(context.Background(), log, machine, data, "userdata")
	if err == nil {
		t.Fatal("expected an error when Info().Get keeps failing after provisioning")
	}
	if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
		t.Errorf("expected a transient error, got terminal error %v", err)
	}

	// ...but the InstanceID and VMTagged are already persisted, so a retry
	// adopts the VM instead of provisioning a second one
	status := machineStatus(t, data)
	if status.InstanceID != testInstanceID {
		t.Errorf("expected InstanceID to be persisted, got %q", status.InstanceID)
	}
	if !status.EngineTagged {
		t.Error("expected VMTagged to be persisted")
	}

	// the updater re-fetched the machine from the fake client, wiping the spec
	setMachineSpec(t, machine)

	// the VM is now visible and powered on, so the retry adopts it
	client.Info().GetCalls(func(context.Context, string) (vsphere.InfoGetResponse, error) {
		return vsphere.InfoGetResponse{
			Identifier: testInstanceID,
			Name:       testMachineName,
			Status:     vsphere.PowerStatePoweredOn,
		}, nil
	})

	inst, err := p.Create(context.Background(), log, machine, data, "userdata")
	if err != nil {
		t.Fatalf("expected the retry to adopt the VM, got error: %v", err)
	}
	if inst.ID() != testInstanceID {
		t.Errorf("expected the adopted instance ID %q, got %q", testInstanceID, inst.ID())
	}
	if client.Provisioning().ProvisionTemplateCallCount() != 1 {
		t.Errorf("expected exactly one provisioning request, got %d", client.Provisioning().ProvisionTemplateCallCount())
	}
}

func TestProvisionVMStatusUpdateFailure(t *testing.T) {
	client := anxsdkfake.NewClient()
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{}, errors.New("engine exploded"))

	rc := hookableReconcileContext("LOCATION-ID", "TEMPLATE-ID", func(rc *reconcileContext) {
		rc.ProviderData.Update = func(*clusterv1alpha1.Machine, ...cloudprovidertypes.MachineModifier) error {
			return errors.New("status update failed")
		}
	})

	_, err := provisionVM(context.Background(), rc, zap.NewNop().Sugar(), client)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "status update failed") {
		t.Errorf("expected the status update error to be joined, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "engine exploded") {
		t.Errorf("expected the provisioning error to be joined, got %q", err.Error())
	}
}

func TestCleanupDeprovisionTimeout(t *testing.T) {
	setFastPolling(t)

	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{Identifier: testInstanceID, Status: vsphere.PowerStatePoweredOn}, nil)
	client.Provisioning().DeprovisionReturns(vsphere.DeprovisioningResponse{Identifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusInProgress,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setProviderStatus(t, machine, anxtypes.ProviderStatus{InstanceID: testInstanceID})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	deleted, err := p.Cleanup(ctx, zap.NewNop().Sugar(), machine, data)
	if err == nil {
		t.Fatal("expected a timeout error while waiting for deprovisioning")
	}
	if deleted {
		t.Error("expected Cleanup to not report the machine as deleted on timeout")
	}
}
