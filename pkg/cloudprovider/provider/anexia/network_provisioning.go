/*
Copyright 2024 The Machine Controller Authors.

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
	"sync"
	"time"

	"github.com/anexia/go-anxsdk/v1/ipam"
	"github.com/anexia/go-anxsdk/v1/vsphere"
	"go.uber.org/zap"

	"k8c.io/machine-controller/sdk/apis/cluster/common"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
)

func networkInterfacesForProvisioning(ctx context.Context, reconcileContext reconcileContext, log *zap.SugaredLogger, addressAPI ipam.AddressAPI) ([]vsphere.ProvisioningRequestNetwork, error) {
	config := reconcileContext.Config

	ret := make([]vsphere.ProvisioningRequestNetwork, len(config.Networks))
	for netIndex, network := range config.Networks {
		addresses := make([]string, len(network.Prefixes))

		for prefixIndex, prefix := range network.Prefixes {
			reservedIP, err := getIPAddress(ctx, reconcileContext, log, &network, prefix, addressAPI)
			if err != nil {
				return nil, newError(common.CreateMachineError, "failed to reserve IP: %v", err)
			}

			addresses[prefixIndex] = reservedIP
		}

		ret[netIndex] = vsphere.ProvisioningRequestNetwork{
			VLan:           network.VlanID,
			IPs:            addresses,
			NicType:        anxtypes.VirtioNIC,
			BandwidthLimit: network.BandwidthLimit,
		}
	}

	return ret, nil
}

// ENGSUP-3404 is about a race condition when reserving IPs - two calls for one
// IP each, coming in at "nearly the same millisecond", can result in both
// reserving the same IP.
//
// The proposed fix was to reserve n IPs in one call, but that would require
// lots of architecture changes - we can't really do the "reserve IPs for all
// the Machines we want to create and then create the Machines" here.
//
// This mutex alleviates the issue enough, that we didn't see it in a long
// time. It's not impossible this race condition was fixed in some other change
// and we weren't told, but I'd rather not test this and risk having problems
// again.. it's not too expensive of a Mutex.
var _engsup3404mutex sync.Mutex

func getIPAddress(ctx context.Context, reconcileContext reconcileContext, log *zap.SugaredLogger, network *resolvedNetwork, prefix string, addressAPI ipam.AddressAPI) (string, error) {
	_engsup3404mutex.Lock()
	defer _engsup3404mutex.Unlock()

	log.Info("Creating a new IP for machine")
	config := reconcileContext.Config

	var prefixIdentifier *string
	if prefix != "" {
		prefixIdentifier = new(prefix)
	}

	res, err := addressAPI.ReserveRandom(ctx, ipam.AddressReserveRandomRequest{
		LocationIdentifier: config.LocationID,
		VlanIdentifier:     network.VlanID,
		PrefixIdentifier:   prefixIdentifier,
		ReservationPeriod:  new(int(anxtypes.IPProvisioningExpires / time.Second)),
		Count:              1,
	})
	if err != nil {
		return "", newError(common.InvalidConfigurationMachineError, "failed to reserve an ip address: %v", err)
	}

	if len(res.Data) < 1 {
		return "", newError(common.InsufficientResourcesMachineError, "no ip address is available for this machine")
	}

	ip := res.Data[0].Text
	identifier := res.Data[0].Identifier

	log.Infow("Successfully created IP", "ip", ip, "ip_identifier", identifier)

	return ip, nil
}
