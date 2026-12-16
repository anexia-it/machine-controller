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
	"testing"

	anxsdkfake "github.com/anexia/go-anxsdk/fake"
	"github.com/anexia/go-anxsdk/paging"
	anxsdkcommon "github.com/anexia/go-anxsdk/v1/common"
	"github.com/anexia/go-anxsdk/v1/ipam"
	"github.com/anexia/go-anxsdk/v1/vsphere"
	"github.com/gophercloud/gophercloud/testhelper"
	"go.uber.org/zap"

	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
	providerconfigtypes "k8c.io/machine-controller/sdk/providerconfig"

	"k8s.io/apimachinery/pkg/runtime"
)

// The providerStatus blobs below are copied from the README. They are the
// statuses of machines deployed with the old (pre-rewrite) provider: they
// carry "conditions" and "networkStatus" fields the new ProviderStatus type no
// longer has. The rewrite must keep working with these - only InstanceID is
// read, everything else has to be silently ignored.
type oldStatusCase struct {
	name             string
	raw              string
	instanceID       string
	provisioningID   string
	deprovisioningID string
}

var oldStatusCases = []oldStatusCase{
	{
		name: "provisioned single stack",
		raw: `{
  "conditions": [
    {
      "lastTransitionTime": "2026-11-03T14:21:34Z",
      "message": "Machine has been successfully provisioned",
      "reason": "Provisioned",
      "status": "True",
      "type": "Provisioned"
    }
  ],
  "deprovisioningID": "",
  "instanceID": "c2c4a43acc8d46588efe35a77e0d8d86",
  "networkStatus": [
    {
      "addresses": [
        {
          "ipProvisioningExpires": "2026-11-03T14:49:55.746643429Z",
          "ipState": "Bound",
          "reservedIP": "10.0.0.5"
        }
      ]
    }
  ],
  "provisioningID": ""
}`,
		instanceID: "c2c4a43acc8d46588efe35a77e0d8d86",
	},
	{
		name: "provisioned dual stack with provisioningID",
		raw: `{
  "conditions": [
    {
      "lastTransitionTime": "2026-08-07T06:39:15Z",
      "message": "Machine has been successfully created",
      "reason": "Provisioned",
      "status": "True",
      "type": "Provisioned"
    }
  ],
  "deprovisioningID": "",
  "instanceID": "2d8a0b02141742da9869e24d737f03a0",
  "networkStatus": [
    {
      "addresses": [
        {
          "ipProvisioningExpires": "2026-08-07T07:09:10.333031051Z",
          "ipState": "Bound",
          "reservedIP": "10.121.128.57"
        },
        {
          "ipProvisioningExpires": "2026-08-07T07:09:11.734159387Z",
          "ipState": "Bound",
          "reservedIP": "2a0b:b580::10:121:128:36"
        }
      ]
    }
  ],
  "provisioningID": "fa6b49a4-178c-4afb-b4f9-f5ce2e75c61"
}`,
		instanceID:     "2d8a0b02141742da9869e24d737f03a0",
		provisioningID: "fa6b49a4-178c-4afb-b4f9-f5ce2e75c61",
	},
	{
		name: "deprovisioning in progress",
		raw: `{
  "conditions": [
    {
      "lastTransitionTime": "2026-11-03T14:23:55Z",
      "message": "Machine has been successfully provisioned",
      "reason": "Provisioned",
      "status": "True",
      "type": "Provisioned"
    }
  ],
  "deprovisioningID": "c3ee4b23-dd84-452b-9c7f-9106716a101b",
  "instanceID": "baddf38f228a42b5a5eac9e7a69ed0f2",
  "networkStatus": [
    {
      "addresses": [
        {
          "ipProvisioningExpires": "2026-11-03T14:52:15.070383602Z",
          "ipState": "Bound",
          "reservedIP": "10.0.0.7"
        }
      ]
    }
  ],
  "provisioningID": ""
}`,
		instanceID:       "baddf38f228a42b5a5eac9e7a69ed0f2",
		deprovisioningID: "c3ee4b23-dd84-452b-9c7f-9106716a101b",
	},
}

func TestRegressionOldProviderStatusParsing(t *testing.T) {
	log := zap.NewNop().Sugar()

	for _, tc := range oldStatusCases {
		t.Run(tc.name, func(t *testing.T) {
			machine := &clusterv1alpha1.Machine{}
			machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(tc.raw)}

			status := getProviderStatus(log, machine)

			// the instance ID the old status carried must survive the rewrite
			testhelper.AssertEquals(t, tc.instanceID, status.InstanceID)
			// provisioning/deprovisioning IDs are preserved as well (debug only)
			testhelper.AssertEquals(t, tc.provisioningID, status.ProvisioningID)
			testhelper.AssertEquals(t, tc.deprovisioningID, status.DeprovisioningID)
		})
	}
}

func TestRegressionOldStatusGet(t *testing.T) {
	for _, tc := range oldStatusCases {
		t.Run(tc.name, func(t *testing.T) {
			client := anxsdkfake.NewClient()
			client.Info().GetReturns(vsphere.InfoGetResponse{
				Identifier: tc.instanceID,
				Name:       testMachineName,
				Status:     vsphere.PowerStatePoweredOn,
			}, nil)

			p, machine, data := newTestProvider(t, client)
			machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(tc.raw)}

			inst, err := p.Get(context.Background(), zap.NewNop().Sugar(), machine, data)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if inst.ID() != tc.instanceID {
				t.Errorf("expected instance ID %q, got %q", tc.instanceID, inst.ID())
			}
			// the VM must be looked up by the stored instance ID, no name search
			if got := client.Info().GetArgs(); len(got) != 1 || got[0].Arg2 != tc.instanceID {
				t.Errorf("expected Info().Get to be called with %q, got %+v", tc.instanceID, got)
			}
		})
	}
}

func TestRegressionOldStatusCleanup(t *testing.T) {
	setFastPolling(t)

	for _, tc := range oldStatusCases {
		t.Run(tc.name, func(t *testing.T) {
			client := anxsdkfake.NewClient()
			client.Info().GetReturns(vsphere.InfoGetResponse{
				Identifier: tc.instanceID,
				Status:     vsphere.PowerStatePoweredOn,
			}, nil)
			client.Provisioning().DeprovisionReturns(vsphere.DeprovisioningResponse{Identifier: testTaskID}, nil)
			client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
				TaskIdentifier: testTaskID,
				Status:         vsphere.ProvisioningStatusSuccess,
			}, nil)

			p, machine, data := newTestProvider(t, client)
			machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(tc.raw)}

			deleted, err := p.Cleanup(context.Background(), zap.NewNop().Sugar(), machine, data)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !deleted {
				t.Error("expected Cleanup to report the machine as deleted")
			}
			if got := client.Provisioning().DeprovisionArgs()[0].Arg2; got != tc.instanceID {
				t.Errorf("expected deprovision of %q, got %q", tc.instanceID, got)
			}
		})
	}
}

func TestRegressionOldStatusCreateAdopts(t *testing.T) {
	tc := oldStatusCases[0]

	client := anxsdkfake.NewClient()
	client.Info().GetReturns(vsphere.InfoGetResponse{
		Identifier: tc.instanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(tc.raw)}

	inst, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inst.ID() != tc.instanceID {
		t.Errorf("expected the existing VM %q to be adopted, got %q", tc.instanceID, inst.ID())
	}
	if client.Provisioning().ProvisionTemplateCallCount() != 0 {
		t.Error("expected no provisioning request when the VM already exists")
	}
}

func TestRegressionOldStatusCreateRecovers(t *testing.T) {
	setFastPolling(t)

	tc := oldStatusCases[0]

	client := anxsdkfake.NewClient()
	// the VM the old status points to is gone (out-of-band delete)
	client.Info().GetReturnsOnCall(0, vsphere.InfoGetResponse{}, &anxsdkcommon.APIError{StatusCode: 404})
	// after provisioning, Create fetches the fresh VM
	client.Info().GetReturnsOnCall(1, vsphere.InfoGetResponse{
		Identifier: testInstanceID,
		Name:       testMachineName,
		Status:     vsphere.PowerStatePoweredOn,
	}, nil)
	client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
		Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
	}, nil)
	client.Provisioning().ProvisionTemplateReturns(vsphere.ProvisioningResponse{TaskIdentifier: testTaskID}, nil)
	client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
		TaskIdentifier: testTaskID,
		Status:         vsphere.ProvisioningStatusSuccess,
		VMIdentifier:   testInstanceID,
	}, nil)

	p, machine, data := newTestProvider(t, client)
	setMachineSpec(t, machine)
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(tc.raw)}

	inst, err := p.Create(context.Background(), zap.NewNop().Sugar(), machine, data, "userdata")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if inst.ID() != testInstanceID {
		t.Errorf("expected a fresh VM %q, got %q", testInstanceID, inst.ID())
	}
	if client.Provisioning().ProvisionTemplateCallCount() != 1 {
		t.Errorf("expected exactly one provisioning request, got %d", client.Provisioning().ProvisionTemplateCallCount())
	}
}

// TestRegressionOldStatusInferred covers further valid and invalid statuses
// that can be inferred from the README examples.
func TestRegressionOldStatusInferred(t *testing.T) {
	log := zap.NewNop().Sugar()

	parse := func(t *testing.T, raw string) anxtypes.ProviderStatus {
		t.Helper()
		machine := &clusterv1alpha1.Machine{}
		machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(raw)}
		return getProviderStatus(log, machine)
	}

	t.Run("instanceID only", func(t *testing.T) {
		status := parse(t, `{"instanceID": "abc123"}`)
		testhelper.AssertEquals(t, "abc123", status.InstanceID)
	})

	t.Run("unknown fields are ignored", func(t *testing.T) {
		status := parse(t, `{"instanceID": "abc123", "someFutureField": {"nested": 1}, "another": true}`)
		testhelper.AssertEquals(t, "abc123", status.InstanceID)
	})

	t.Run("no instanceID falls back to name search", func(t *testing.T) {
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
		// provisioningID set but no instanceID - a machine that was still
		// provisioning under the old code
		machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte(`{"provisioningID": "task-1"}`)}

		inst, err := p.Get(context.Background(), log, machine, data)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if inst.ID() != testInstanceID {
			t.Errorf("expected the VM found by name %q, got %q", testInstanceID, inst.ID())
		}
		if client.Search().ByNameCallCount() != 1 {
			t.Errorf("expected exactly one name search, got %d", client.Search().ByNameCallCount())
		}
	})

	t.Run("instanceID as number is invalid but must not panic", func(t *testing.T) {
		status := parse(t, `{"instanceID": 123}`)
		testhelper.AssertEquals(t, "", status.InstanceID)
	})

	t.Run("top-level array is invalid but must not panic", func(t *testing.T) {
		status := parse(t, `[1, 2, 3]`)
		testhelper.AssertEquals(t, "", status.InstanceID)
	})
}

// TestRegressionProviderSpec guards the providerSpec JSON compatibility: the
// current networks-array form, the deprecated top-level vlanID and token, and
// wrong JSON that must be rejected by the strict decoder.
func TestRegressionProviderSpec(t *testing.T) {
	parse := func(t *testing.T, raw string) (*anxtypes.RawConfig, error) {
		t.Helper()
		return anxtypes.GetConfig(providerconfigtypes.Config{CloudProviderSpec: runtime.RawExtension{Raw: []byte(raw)}})
	}

	t.Run("current spec with networks array", func(t *testing.T) {
		raw := `{
  "locationID": "loc",
  "templateID": "tpl",
  "cpus": 4,
  "memory": 8192,
  "diskSize": 50,
  "diskPerformanceType": "ENT6",
  "disks": [{"size": 100, "performanceType": "ENT6"}],
  "networks": [
    {"vlan": "17825213", "prefixes": ["0987654"], "bandwidthLimit": 10000}
  ]
}`
		config, err := parse(t, raw)
		testhelper.AssertNoErr(t, err)
		testhelper.AssertEquals(t, 1, len(config.Networks))
		testhelper.AssertEquals(t, "17825213", config.Networks[0].VlanID)
		testhelper.AssertDeepEquals(t, []string{"0987654"}, config.Networks[0].PrefixIDs)
		testhelper.AssertDeepEquals(t, 10000, config.Networks[0].BandwidthLimit)
	})

	t.Run("networks array without bandwidthLimit defaults to 1000", func(t *testing.T) {
		raw := `{
  "locationID": "loc",
  "templateID": "tpl",
  "cpus": 4,
  "memory": 8192,
  "diskSize": 50,
  "networks": [{"vlan": "17825213", "prefixes": ["0987654"]}]
}`
		config, err := parse(t, raw)
		testhelper.AssertNoErr(t, err)

		networks, err := resolveNetworkConfig(zap.NewNop().Sugar(), *config)
		testhelper.AssertNoErr(t, err)
		testhelper.AssertEquals(t, 1, len(*networks))
		testhelper.AssertEquals(t, defaultBandwidthLimit, (*networks)[0].BandwidthLimit)
	})

	t.Run("previous spec with deprecated top-level vlanID", func(t *testing.T) {
		raw := `{
  "locationID": "loc",
  "templateID": "tpl",
  "cpus": 4,
  "memory": 8192,
  "diskSize": 50,
  "vlanID": "legacy-vlan"
}`
		config, err := parse(t, raw)
		testhelper.AssertNoErr(t, err)
		testhelper.AssertEquals(t, "legacy-vlan", config.VlanID)
		testhelper.AssertEquals(t, 0, len(config.Networks))

		// resolving the legacy config must yield one network without a prefix
		networks, err := resolveNetworkConfig(zap.NewNop().Sugar(), *config)
		testhelper.AssertNoErr(t, err)
		testhelper.AssertEquals(t, 1, len(*networks))
		testhelper.AssertEquals(t, "legacy-vlan", (*networks)[0].VlanID)
		testhelper.AssertDeepEquals(t, []string{""}, (*networks)[0].Prefixes)
		testhelper.AssertEquals(t, defaultBandwidthLimit, (*networks)[0].BandwidthLimit)
	})

	t.Run("previous spec with deprecated token is accepted", func(t *testing.T) {
		raw := `{
  "token": "old-api-token",
  "locationID": "loc",
  "templateID": "tpl",
  "cpus": 4,
  "memory": 8192,
  "diskSize": 50,
  "networks": [{"vlan": "v", "prefixes": ["p"]}]
}`
		_, err := parse(t, raw)
		testhelper.AssertNoErr(t, err)
	})

	t.Run("malformed JSON is rejected", func(t *testing.T) {
		_, err := parse(t, `{not json`)
		testhelper.AssertErr(t, err)
	})

	t.Run("wrong field type is rejected", func(t *testing.T) {
		_, err := parse(t, `{"cpus": "many"}`)
		testhelper.AssertErr(t, err)
	})

	t.Run("unknown field is rejected", func(t *testing.T) {
		_, err := parse(t, `{"locationID": "loc", "templateID": "tpl", "cpus": 4, "memory": 8192, "diskSize": 50, "unknownField": 1}`)
		testhelper.AssertErr(t, err)
	})
}
