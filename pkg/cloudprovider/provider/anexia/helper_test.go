/*
Copyright 2022 The Machine Controller Authors.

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
	"testing"
	"time"

	"github.com/anexia/go-anxsdk"
	anxsdkfake "github.com/anexia/go-anxsdk/fake"
	"github.com/anexia/go-anxsdk/v1/vsphere"
	"github.com/gophercloud/gophercloud/testhelper"
	"go.uber.org/zap"

	cloudprovidertypes "k8c.io/machine-controller/pkg/cloudprovider/types"
	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
	providerconfigtypes "k8c.io/machine-controller/sdk/providerconfig"
	"k8c.io/machine-controller/sdk/providerconfig/configvar"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	fakectrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Fixture values shared across the test files in this package.
const (
	testMachineDeploymentName = "TestMachineDeployment"
	testMachineSetName        = "TestMachineSet"
	testMachineName           = "TestMachine"
	testTaskID                = "TASK-ID"
	testInstanceID            = "INSTANCE-ID"
	testProvisioningID        = "PROVISIONING-ID"
	testIPIdentifier          = "IP-ID"
	testPrefixID              = "0987654"

	testPublicIPv4  = "8.8.8.8"
	testPublicIPv6  = "2001:db8::2"
	testPrivateIPv4 = "10.0.0.2"
	testPrivateIPv6 = "fda0:23::2"
)

type ProvisionVMTestCase struct {
	ReconcileContext reconcileContext
	AssertRequest    func(request *vsphere.ProvisioningRequest)
}

type ConfigTestCase struct {
	Name   string
	Config anxtypes.RawConfig
	Error  error
}

type ValidateCallTestCase struct {
	Name          string
	Spec          clusterv1alpha1.MachineSpec
	ExpectedError error
}

func getSpecsForValidationTest(t *testing.T, configCases []ConfigTestCase) []ValidateCallTestCase {
	var testCases []ValidateCallTestCase

	for _, configCase := range configCases {
		jsonConfig, err := json.Marshal(configCase.Config)
		testhelper.AssertNoErr(t, err)
		jsonProviderConfig, err := json.Marshal(providerconfigtypes.Config{
			CloudProviderSpec:   runtime.RawExtension{Raw: jsonConfig},
			OperatingSystemSpec: runtime.RawExtension{Raw: []byte("{}")},
		})
		testhelper.AssertNoErr(t, err)
		testCases = append(testCases, ValidateCallTestCase{
			Spec: clusterv1alpha1.MachineSpec{
				ProviderSpec: clusterv1alpha1.ProviderSpec{
					Value: &runtime.RawExtension{Raw: jsonProviderConfig},
				},
			},
			ExpectedError: configCase.Error,
			Name:          configCase.Name,
		})
	}
	return testCases
}

// this generates a full config and allows hooking into it to e.g. remove a value.
func hookableConfig(hook func(*anxtypes.RawConfig)) anxtypes.RawConfig {
	config := anxtypes.RawConfig{
		CPUs: 1,

		CPUPerformanceType: "performance",

		Memory: 2,

		DiskSize:            5,
		DiskPerformanceType: "ENT2",

		Disks: []anxtypes.RawDisk{
			{Size: 5, PerformanceType: "ENT6"},
		},

		Networks: []anxtypes.RawNetwork{
			{VlanID: "test-vlan", PrefixIDs: []string{"test-prefix"}},
		},

		LocationID: "test-location",
		TemplateID: "test-template-id",
	}

	if hook != nil {
		hook(&config)
	}

	return config
}

// this generates a full reconcileContext with some default values and allows hooking into it to e.g. remove/overwrite a value.
func hookableReconcileContext(locationID string, templateID string, hook func(*reconcileContext)) reconcileContext {
	context := reconcileContext{
		Machine: &clusterv1alpha1.Machine{
			ObjectMeta: metav1.ObjectMeta{Name: "TestMachine"},
		},
		Status:   &anxtypes.ProviderStatus{},
		UserData: "",
		Config: resolvedConfig{
			LocationID:          locationID,
			TemplateID:          templateID,
			DiskSize:            5,
			DiskPerformanceType: string(vsphere.DiskTypeENT4),
			Networks: []resolvedNetwork{
				{
					VlanID: "VLAN-ID",
					Prefixes: []string{
						"Prefix-ID",
					},
				},
			},
			CPUs:               5,
			CPUPerformanceType: string(vsphere.CPUPerformanceTypeEnterprise),
			Memory:             5,
			SSHPublicKeys: []string{
				"ssh-ed25519 AAAAC3Nza test1",
				"ssh-rsa AAAAB3NzaC1yc test2",
			},
		},
		ProviderData: &cloudprovidertypes.ProviderData{
			Update: func(*clusterv1alpha1.Machine, ...cloudprovidertypes.MachineModifier) error {
				return nil
			},
		},
		ProviderConfig: &providerconfigtypes.Config{
			Network: &providerconfigtypes.NetworkConfig{
				DNS: providerconfigtypes.DNSConfig{
					Servers: []string{
						"1.1.1.1",
						"192.168.0.1",
						"192.168.0.2",
						"192.168.0.3",
					},
				},
			},
		},
	}

	if hook != nil {
		hook(&context)
	}

	return context
}

// newTestProvider wires the provider up against the given fake client and a
// fake kube client holding a MachineDeployment/MachineSet/Machine. The
// machine's status updates are persisted to the fake kube client, so tests can
// read them back via machineStatus.
func newTestProvider(t *testing.T, client *anxsdkfake.Client) (*provider, *clusterv1alpha1.Machine, *cloudprovidertypes.ProviderData) {
	t.Helper()

	original := getSDKClient
	getSDKClient = func(*string) anxsdk.ClientAPI { return client }
	t.Cleanup(func() { getSDKClient = original })

	if err := clusterv1alpha1.SchemeBuilder.AddToScheme(scheme.Scheme); err != nil {
		t.Fatalf("failed to add clusterv1alpha1 to scheme: %v", err)
	}

	machinedeployment := &clusterv1alpha1.MachineDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachineDeploymentName,
			Labels: map[string]string{
				"ake-nodepool":                      "NODEPOOL-ID-OLD-POSITION",
				"ake.k8s.anx.io/nodepool-engine-id": "NODEPOOL-ID-NEW-POSITION",
			},
		},
	}
	machineset := &clusterv1alpha1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachineSetName,
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "MachineDeployment",
					Name: testMachineDeploymentName,
				},
			},
		},
	}
	machine := &clusterv1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name: testMachineName,
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "MachineSet",
					Name: testMachineSetName,
				},
			},
		},
	}

	var kubeClient = fakectrlruntimeclient.
		NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(machinedeployment, machineset, machine).
		Build()

	data := &cloudprovidertypes.ProviderData{
		Update: cloudprovidertypes.GetMachineUpdater(context.Background(), kubeClient),
		Client: kubeClient,
	}

	p := New(configvar.NewResolver(context.Background(), kubeClient)).(*provider)

	return p, machine, data
}

// setMachineSpec sets a full, valid anexia provider spec on the machine so
// Create can resolve it.
func setMachineSpec(t *testing.T, machine *clusterv1alpha1.Machine) {
	t.Helper()

	rawConfig, err := json.Marshal(hookableConfig(nil))
	testhelper.AssertNoErr(t, err)
	rawProviderConfig, err := json.Marshal(providerconfigtypes.Config{
		CloudProviderSpec:   runtime.RawExtension{Raw: rawConfig},
		OperatingSystemSpec: runtime.RawExtension{Raw: []byte("{}")},
	})
	testhelper.AssertNoErr(t, err)

	machine.Spec.ProviderSpec = clusterv1alpha1.ProviderSpec{
		Value: &runtime.RawExtension{Raw: rawProviderConfig},
	}
}

// setFastPolling shrinks the provisioning and power-on poll intervals so tests
// exercising multiple poll iterations finish quickly.
func setFastPolling(t *testing.T) {
	t.Helper()

	original := provisioningPollInterval
	provisioningPollInterval = time.Millisecond
	t.Cleanup(func() { provisioningPollInterval = original })

	powerOnOriginal := powerOnPollInterval
	powerOnPollInterval = time.Millisecond
	t.Cleanup(func() { powerOnPollInterval = powerOnOriginal })
}

// machineStatus reads back the provider status that was persisted to the fake
// kube client.
func machineStatus(t *testing.T, data *cloudprovidertypes.ProviderData) anxtypes.ProviderStatus {
	t.Helper()

	machine := &clusterv1alpha1.Machine{}
	if err := data.Client.Get(context.Background(), ctrlruntimeclient.ObjectKey{Name: testMachineName}, machine); err != nil {
		t.Fatalf("failed to get machine from kube client: %v", err)
	}

	return getProviderStatus(zap.NewNop().Sugar(), machine)
}
