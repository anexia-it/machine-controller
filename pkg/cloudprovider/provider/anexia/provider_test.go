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
	"github.com/gophercloud/gophercloud/testhelper"
	"go.uber.org/zap"

	cloudprovidererrors "k8c.io/machine-controller/pkg/cloudprovider/errors"
	cloudprovidertypes "k8c.io/machine-controller/pkg/cloudprovider/types"
	clusterv1alpha1 "k8c.io/machine-controller/sdk/apis/cluster/v1alpha1"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
	providerconfigtypes "k8c.io/machine-controller/sdk/providerconfig"
	"k8c.io/machine-controller/sdk/providerconfig/configvar"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	TestIdentifier   = "TestIdent"
	testTemplateName = "test-template"

	// testTemplateBuildOld is the oldest build of testTemplateName.
	testTemplateBuildOld = "b01"
)

func TestAnexiaProvider(t *testing.T) {
	log := zap.NewNop().Sugar()

	t.Run("Test provision VM", func(t *testing.T) {
		setFastPolling(t)

		testCases := []ProvisionVMTestCase{
			{
				// Provision a generic VM with some custom dns entries
				ReconcileContext: hookableReconcileContext("LOCATION-ID", "TEMPLATE-ID", func(rc *reconcileContext) {
					rc.UserData = "#!/usr/bin/bash\n echo asdf"
					rc.ProviderConfig = &providerconfigtypes.Config{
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
					}
				}),
				AssertRequest: func(request *vsphere.ProvisioningRequest) {
					testhelper.AssertEquals(t, "enterprise", string(*request.CPUPerformanceType))
					testhelper.AssertEquals(t, "ENT4", string(*request.DiskType))
					testhelper.AssertEquals(t, testMachineName, request.Hostname)
					testhelper.AssertEquals(t, 5, *request.MemoryMB)

					testhelper.AssertEquals(t, "1.1.1.1", *request.DNS1)
					testhelper.AssertEquals(t, "192.168.0.1", *request.DNS2)
					testhelper.AssertEquals(t, "192.168.0.2", *request.DNS3)
					testhelper.AssertEquals(t, "192.168.0.3", *request.DNS4)

					testhelper.AssertEquals(t, 1, len(request.Network))
					testhelper.AssertEquals(t, "VLAN-ID", request.Network[0].VLan)
					testhelper.AssertEquals(t, anxtypes.VirtioNIC, request.Network[0].NicType)
					testhelper.AssertDeepEquals(t, []string{testPublicIPv4}, request.Network[0].IPs)
					testhelper.AssertEquals(t, "IyEvdXNyL2Jpbi9iYXNoCiBlY2hvIGFzZGY=", *request.Script) // user-data script as base64
					testhelper.AssertEquals(t, "ssh-ed25519 AAAAC3Nza test1\nssh-rsa AAAAB3NzaC1yc test2", *request.SSH)
				},
			},
			{
				// Provision a VM without any ProviderConfig
				ReconcileContext: hookableReconcileContext("LOCATION-ID", "TEMPLATE-ID-NO-NETWORK-CONFIG", func(rc *reconcileContext) {
					rc.ProviderConfig = &providerconfigtypes.Config{}
				}),
				AssertRequest: func(request *vsphere.ProvisioningRequest) {
					if request.DNS1 != nil || request.DNS2 != nil || request.DNS3 != nil || request.DNS4 != nil {
						t.Error("expected no DNS servers to be set")
					}
				},
			},
			{
				ReconcileContext: hookableReconcileContext("LOCATION-ID", "ADDITIONAL-DISKS", func(rc *reconcileContext) {
					rc.Config.Disks = append(rc.Config.Disks, anxtypes.RawDisk{
						Size:            10,
						PerformanceType: "STD1",
					})
				}),
				AssertRequest: func(request *vsphere.ProvisioningRequest) {
					testhelper.AssertEquals(t, 5, *request.DiskGB)
					testhelper.AssertDeepEquals(t, []vsphere.ProvisioningRequestAdditionalDisk{
						{GB: 10, Type: "STD1"},
					}, request.AdditionalDisks)
				},
			},
			{
				// Provision a generic VM with an increased bandwidth limit
				ReconcileContext: hookableReconcileContext("LOCATION-ID", "INCREASED-BANDWIDTH-LIMIT", func(rc *reconcileContext) {
					rc.Config.Networks[0].BandwidthLimit = 10000
				}),
				AssertRequest: func(request *vsphere.ProvisioningRequest) {
					testhelper.AssertEquals(t, 10000, request.Network[0].BandwidthLimit)
				},
			},
			{
				// Provision a generic VM with an availability zone
				ReconcileContext: hookableReconcileContext("LOCATION-ID", "SET-AVAILABILITY-ZONE", func(rc *reconcileContext) {
					rc.Config.AvailabilityZone = "zone"
				}),
				AssertRequest: func(request *vsphere.ProvisioningRequest) {
					testhelper.AssertEquals(t, "zone", *request.AvailabilityZone)
				},
			},
		}

		for _, testCase := range testCases {
			client := anxsdkfake.NewClient()
			client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
				Data: []ipam.AddressReserveResponseItem{
					{
						Identifier: testIPIdentifier,
						Text:       testPublicIPv4,
					},
				},
			}, nil)
			client.Provisioning().ProvisionTemplateCalls(func(_ context.Context, _, _ string, request vsphere.ProvisioningRequest) (vsphere.ProvisioningResponse, error) {
				testCase.AssertRequest(&request)
				return vsphere.ProvisioningResponse{TaskIdentifier: testCase.ReconcileContext.Config.TemplateID}, nil
			})
			client.Provisioning().GetProvisioningProgressReturns(vsphere.ProvisioningProgress{
				TaskIdentifier: testCase.ReconcileContext.Config.TemplateID,
				Progress:       100,
				VMIdentifier:   "VM-IDENTIFIER",
				Status:         vsphere.ProvisioningStatusSuccess,
			}, nil)

			_, err := provisionVM(context.Background(), testCase.ReconcileContext, log, client)
			testhelper.AssertNoErr(t, err)
		}
	})

	t.Run("Test resolve network", func(t *testing.T) {
		type testCase struct {
			config          anxtypes.RawConfig
			expectedError   string
			expectedNetwork []resolvedNetwork
		}

		testCases := []testCase{
			{
				// Failing to parse should mention the reason
				config: hookableConfig(func(c *anxtypes.RawConfig) {
					c.Networks = []anxtypes.RawNetwork{
						{
							VlanID:         "17825213",
							PrefixIDs:      []string{testPrefixID},
							BandwidthLimit: 19,
						},
					}
				}),
				expectedError:   "failed to parse bandwidth limit",
				expectedNetwork: []resolvedNetwork{},
			},
			{
				// Without Bandwidth specified
				config: hookableConfig(func(c *anxtypes.RawConfig) {
					c.Networks = []anxtypes.RawNetwork{
						{
							VlanID:    "17825213",
							PrefixIDs: []string{testPrefixID},
						},
					}
				}),
				expectedError: "",
				expectedNetwork: []resolvedNetwork{
					{
						VlanID:         "17825213",
						Prefixes:       []string{testPrefixID},
						BandwidthLimit: defaultBandwidthLimit,
					},
				},
			},
			{
				// With one valid network
				config: hookableConfig(func(c *anxtypes.RawConfig) {
					c.Networks = []anxtypes.RawNetwork{
						{
							VlanID:         "17825213",
							PrefixIDs:      []string{testPrefixID},
							BandwidthLimit: 10000,
						},
					}
				}),
				expectedError: "",
				expectedNetwork: []resolvedNetwork{
					{
						VlanID:         "17825213",
						Prefixes:       []string{testPrefixID},
						BandwidthLimit: 10000,
					},
				},
			},
		}

		for _, testCase := range testCases {
			resolvedNetworks, err := resolveNetworkConfig(log, testCase.config)
			if testCase.expectedError != "" {
				testhelper.AssertErr(t, err)
				testhelper.AssertEquals(t, true, strings.Contains(err.Error(), testCase.expectedError))
				continue
			} else {
				testhelper.AssertNoErr(t, err)
				for ni, network := range *resolvedNetworks {
					testhelper.AssertEquals(t, testCase.expectedNetwork[ni].VlanID, network.VlanID)
					for pi, prefix := range network.Prefixes {
						testhelper.AssertEquals(t, testCase.expectedNetwork[ni].Prefixes[pi], prefix)
					}
					testhelper.AssertEquals(t, testCase.expectedNetwork[ni].BandwidthLimit, network.BandwidthLimit)
				}
			}
		}
	})

	t.Run("Test resolve template", func(t *testing.T) {
		type testCase struct {
			config             anxtypes.RawConfig
			expectedError      string
			expectedTemplateID string
		}

		testCases := []testCase{
			// fail
			{
				// Template name does not exist
				config:        hookableConfig(func(c *anxtypes.RawConfig) { c.Template = "non-existing-template-name" }),
				expectedError: "failed to retrieve named template",
			},
			{
				// Template build does not exist
				config: hookableConfig(func(c *anxtypes.RawConfig) {
					c.Template = testTemplateName
					c.TemplateBuild = "b42"
				}),
				expectedError: "failed to retrieve named template",
			},
			// pass
			{
				// With named template
				config:             hookableConfig(func(c *anxtypes.RawConfig) { c.Template = testTemplateName; c.TemplateID = "" }),
				expectedTemplateID: "TEMPLATE-ID",
			},
			{
				// With named template and not latest build
				config: hookableConfig(func(c *anxtypes.RawConfig) {
					c.Template = testTemplateName
					c.TemplateBuild = testTemplateBuildOld
				}),
				expectedTemplateID: "TEMPLATE-ID-OLD-BUILD",
			},
		}

		client := anxsdkfake.NewClient()
		client.Provisioning().FindNamedTemplateCalls(func(_ context.Context, _, name, build string) (*vsphere.TemplateResponse, error) {
			switch {
			case name != testTemplateName:
				return nil, errors.New("template not found")
			case build != "" && build != testTemplateBuildOld:
				return nil, errors.New("template not found")
			case build == testTemplateBuildOld:
				return &vsphere.TemplateResponse{ID: "TEMPLATE-ID-OLD-BUILD", Name: name, Build: build}, nil
			default:
				return &vsphere.TemplateResponse{ID: "TEMPLATE-ID", Name: name, Build: "b02"}, nil
			}
		})

		for _, testCase := range testCases {
			templateID, err := resolveTemplateID(context.Background(), client.Provisioning(), testCase.config, "foo")
			if testCase.expectedError != "" {
				if err != nil {
					testhelper.AssertErr(t, err)
					testhelper.AssertEquals(t, true, strings.Contains(err.Error(), testCase.expectedError))
					continue
				}
			} else {
				testhelper.AssertNoErr(t, err)
				testhelper.AssertEquals(t, testCase.expectedTemplateID, templateID)
			}
		}
	})

	t.Run("Test getIPAddress", func(t *testing.T) {
		client := anxsdkfake.NewClient()
		client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{
			Data: []ipam.AddressReserveResponseItem{{Identifier: testIPIdentifier, Text: testPublicIPv4}},
		}, nil)

		reconcileCtx := reconcileContext{Config: resolvedConfig{LocationID: "LOCATION-ID"}}

		reservedIP, err := getIPAddress(context.Background(), reconcileCtx, log, &resolvedNetwork{VlanID: "VLAN-ID"}, "Prefix-ID", client.Addresses())
		testhelper.AssertNoErr(t, err)
		testhelper.AssertEquals(t, testPublicIPv4, reservedIP)
		testhelper.AssertEquals(t, 1, client.Addresses().ReserveRandomCallCount())

		request := client.Addresses().ReserveRandomArgs()[0].Arg2
		testhelper.AssertEquals(t, "LOCATION-ID", request.LocationIdentifier)
		testhelper.AssertEquals(t, "VLAN-ID", request.VlanIdentifier)
		testhelper.AssertEquals(t, "Prefix-ID", *request.PrefixIdentifier)
		testhelper.AssertEquals(t, int(anxtypes.IPProvisioningExpires/time.Second), *request.ReservationPeriod)
		testhelper.AssertEquals(t, 1, request.Count)
	})
}

func TestValidate(t *testing.T) {
	configCases := []ConfigTestCase{
		{
			Name:   "no cpu count",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.CPUs = 0 }),
			Error:  errors.New("cpu count is missing"),
		},
		{
			Name:   "no disk size",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.DiskSize = 0 }),
			Error:  errors.New("disk size is missing"),
		},
		{
			Name:   "invalid disk performance type",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.DiskPerformanceType = "speed" }),
			Error:  vsphere.ErrInvalidDiskType,
		},
		{
			Name:   "wrong cpu performance type",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.CPUPerformanceType = "superfast" }),
			Error:  vsphere.ErrInvalidCPUPerformanceType,
		},
		{
			Name:   "no disk size for additional disk disk",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.Disks[0].Size = 0 }),
			Error:  errors.New("disk size for disk 0 is missing"),
		},
		{
			Name:   "no disk performance type for additional disk disk",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.Disks[0].PerformanceType = "" }),
			Error:  vsphere.ErrInvalidDiskType,
		},
		{
			Name:   "no memory",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.Memory = 0 }),
			Error:  errors.New("memory size is missing"),
		},
		{
			Name:   "no location id",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.LocationID = "" }),
			Error:  errors.New("location id is missing"),
		},
		{
			Name:   "no networks",
			Config: hookableConfig(func(c *anxtypes.RawConfig) { c.Networks = []anxtypes.RawNetwork{} }),
			Error:  errors.New("no networks configured"),
		},
		{
			Name: "combined",
			Config: hookableConfig(func(c *anxtypes.RawConfig) {
				c.CPUs = 0
				c.Memory = 0
			}),
			Error: errors.Join(errors.New("cpu count is missing"), errors.New("memory size is missing")),
		},
		{
			Name:   "default is valid",
			Config: hookableConfig(nil),
			Error:  nil,
		},
		{
			Name: "empty performance types default",
			Config: hookableConfig(func(c *anxtypes.RawConfig) {
				c.CPUPerformanceType = ""
				c.DiskPerformanceType = ""
			}),
			Error: nil,
		},
		{
			Name: "legacy vlanID only",
			Config: hookableConfig(func(c *anxtypes.RawConfig) {
				c.Networks = []anxtypes.RawNetwork{}
				c.VlanID = "legacy-vlan"
			}),
			Error: nil,
		},
	}

	provider := New(configvar.NewResolver(context.Background(), fake.NewClientBuilder().Build()))
	for _, testCase := range getSpecsForValidationTest(t, configCases) {
		testCase := testCase
		t.Run(testCase.Name, func(t *testing.T) {
			err := provider.Validate(context.Background(), zap.NewNop().Sugar(), testCase.Spec)
			if testCase.ExpectedError != nil {
				if !errors.Is(err, testCase.ExpectedError) {
					testhelper.AssertEquals(t, testCase.ExpectedError.Error(), err.Error())
				}
			} else {
				testhelper.AssertEquals(t, testCase.ExpectedError, err)
			}
		})
	}
}

func TestResolveConfigDefaults(t *testing.T) {
	config := hookableConfig(func(c *anxtypes.RawConfig) {
		c.CPUPerformanceType = ""
		c.DiskPerformanceType = ""
	})

	resolved, err := resolveConfig(context.Background(), zap.NewNop().Sugar(), config)
	testhelper.AssertNoErr(t, err)
	testhelper.AssertEquals(t, string(vsphere.CPUPerformanceTypePerformance), resolved.CPUPerformanceType)
	testhelper.AssertEquals(t, string(vsphere.DiskTypeENT6), resolved.DiskPerformanceType)
}

func TestLegacyVlanIDNetwork(t *testing.T) {
	log := zap.NewNop().Sugar()

	config := hookableConfig(func(c *anxtypes.RawConfig) {
		c.Networks = []anxtypes.RawNetwork{}
		c.VlanID = "legacy-vlan"
	})

	networks, err := resolveNetworkConfig(log, config)
	testhelper.AssertNoErr(t, err)
	testhelper.AssertEquals(t, 1, len(*networks))
	testhelper.AssertEquals(t, "legacy-vlan", (*networks)[0].VlanID)
	testhelper.AssertDeepEquals(t, []string{""}, (*networks)[0].Prefixes)
}

func TestGetConfigStrict(t *testing.T) {
	t.Run("valid config parses", func(t *testing.T) {
		raw, err := json.Marshal(hookableConfig(nil))
		testhelper.AssertNoErr(t, err)
		_, err = anxtypes.GetConfig(providerconfigtypes.Config{CloudProviderSpec: runtime.RawExtension{Raw: raw}})
		testhelper.AssertNoErr(t, err)
	})

	t.Run("unknown field is rejected", func(t *testing.T) {
		_, err := anxtypes.GetConfig(providerconfigtypes.Config{CloudProviderSpec: runtime.RawExtension{Raw: []byte(`{"unknownField": 1}`)}})
		testhelper.AssertErr(t, err)
	})
}

func TestGetProviderStatus(t *testing.T) {
	machine := &clusterv1alpha1.Machine{}
	providerStatus := anxtypes.ProviderStatus{
		InstanceID: "InstanceID",
	}
	providerStatusJSON, err := json.Marshal(providerStatus)
	testhelper.AssertNoErr(t, err)
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: providerStatusJSON}

	returnedStatus := getProviderStatus(zap.NewNop().Sugar(), machine)

	testhelper.AssertEquals(t, "InstanceID", returnedStatus.InstanceID)
}

func TestGetProviderStatusCorrupt(t *testing.T) {
	machine := &clusterv1alpha1.Machine{}
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: []byte("{not json")}

	// A corrupt status must not block the flow - a fresh, empty status is
	// returned instead of an error.
	status := getProviderStatus(zap.NewNop().Sugar(), machine)
	testhelper.AssertEquals(t, "", status.InstanceID)
}

func TestUpdateStatus(t *testing.T) {
	machine := &clusterv1alpha1.Machine{}
	providerStatus := anxtypes.ProviderStatus{
		InstanceID: "InstanceID",
	}
	providerStatusJSON, err := json.Marshal(providerStatus)
	testhelper.AssertNoErr(t, err)
	machine.Status.ProviderStatus = &runtime.RawExtension{Raw: providerStatusJSON}

	called := false
	err = updateMachineStatus(machine, providerStatus, func(paramMachine *clusterv1alpha1.Machine, _ ...cloudprovidertypes.MachineModifier) error {
		called = true
		testhelper.AssertEquals(t, machine, paramMachine)
		status := getProviderStatus(zap.NewNop().Sugar(), machine)
		testhelper.AssertEquals(t, status.InstanceID, providerStatus.InstanceID)
		return nil
	})

	testhelper.AssertEquals(t, true, called)
	testhelper.AssertNoErr(t, err)
}

func Test_wrapAnexiaError(t *testing.T) {
	t.Run("go-anxsdk 403 APIError should convert to TerminalError", func(t *testing.T) {
		var err error = &anxsdkcommon.APIError{StatusCode: http.StatusForbidden}
		err = wrapAnexiaError(err, "foo")
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); !ok {
			t.Errorf("unexpected error %#v, expected TerminalError", err)
		}
	})

	t.Run("go-anxsdk 401 APIError should convert to TerminalError", func(t *testing.T) {
		var err error = &anxsdkcommon.APIError{StatusCode: http.StatusUnauthorized}
		err = wrapAnexiaError(err, "foo")
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); !ok {
			t.Errorf("unexpected error %#v, expected TerminalError", err)
		}
	})

	t.Run("go-anxsdk 404 APIError should convert to NotFoundError", func(t *testing.T) {
		var err error = &anxsdkcommon.APIError{StatusCode: http.StatusNotFound}
		err = wrapAnexiaError(err, "foo")
		if ok := cloudprovidererrors.IsNotFound(err); !ok {
			t.Errorf("unexpected error %#v, expected ErrInstanceNotFound", err)
		}
	})

	t.Run("go-anxsdk unspecific APIError shouldn't convert to TerminalError", func(t *testing.T) {
		var err error = &anxsdkcommon.APIError{StatusCode: http.StatusInternalServerError}
		err = wrapAnexiaError(err, "foo")
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
			t.Errorf("unexpected error %#v, expected no TerminalError", err)
		}
	})
}

func TestGetIPAddressErrors(t *testing.T) {
	log := zap.NewNop().Sugar()
	reconcileCtx := reconcileContext{Config: resolvedConfig{LocationID: "LOCATION-ID"}}

	t.Run("transient error stays transient", func(t *testing.T) {
		client := anxsdkfake.NewClient()
		client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{}, errors.New("ipam down"))

		_, err := getIPAddress(context.Background(), reconcileCtx, log, &resolvedNetwork{VlanID: "VLAN-ID"}, "Prefix-ID", client.Addresses())
		if err == nil {
			t.Fatal("expected an error")
		}
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); ok {
			t.Errorf("expected a transient error, got terminal error %v", err)
		}
	})

	t.Run("forbidden maps to invalid credentials", func(t *testing.T) {
		client := anxsdkfake.NewClient()
		client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{}, &anxsdkcommon.APIError{StatusCode: http.StatusForbidden})

		_, err := getIPAddress(context.Background(), reconcileCtx, log, &resolvedNetwork{VlanID: "VLAN-ID"}, "Prefix-ID", client.Addresses())
		if err == nil {
			t.Fatal("expected an error")
		}
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); !ok {
			t.Fatalf("expected a terminal error, got %v", err)
		}
		if !strings.Contains(err.Error(), "invalid credentials") {
			t.Errorf("expected the invalid-credentials message, got %q", err.Error())
		}
	})

	t.Run("no address available is terminal", func(t *testing.T) {
		client := anxsdkfake.NewClient()
		client.Addresses().ReserveRandomReturns(paging.PagedResponse[ipam.AddressReserveResponseItem]{}, nil)

		_, err := getIPAddress(context.Background(), reconcileCtx, log, &resolvedNetwork{VlanID: "VLAN-ID"}, "Prefix-ID", client.Addresses())
		if err == nil {
			t.Fatal("expected an error")
		}
		if ok, _, _ := cloudprovidererrors.IsTerminalError(err); !ok {
			t.Errorf("expected a terminal error, got %v", err)
		}
		if !strings.Contains(err.Error(), "no ip address is available") {
			t.Errorf("expected the insufficient-resources message, got %q", err.Error())
		}
	})
}
