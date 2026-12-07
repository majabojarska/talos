// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package runtime

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/gen/optional"
	"go.uber.org/zap"

	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"github.com/siderolabs/talos/pkg/machinery/resources/runtime"
)

// TrustdServiceConfigController provides trustd service configuration: the addresses trustd listens on.
//
// trustd listens only on the routed node addresses (and loopback) instead of the wildcard address,
// so that it doesn't conflict with other services listening on the same port on the addresses
// which are not routed (e.g. Omni on the SideroLink address).
type TrustdServiceConfigController struct{}

// Name implements controller.Controller interface.
func (ctrl *TrustdServiceConfigController) Name() string {
	return "runtime.TrustdServiceConfigController"
}

// Inputs implements controller.Controller interface.
func (ctrl *TrustdServiceConfigController) Inputs() []controller.Input {
	return []controller.Input{
		{
			Namespace: network.NamespaceName,
			Type:      network.NodeAddressType,
			ID:        optional.Some(network.NodeAddressRoutedID),
			Kind:      controller.InputWeak,
		},
	}
}

// Outputs implements controller.Controller interface.
func (ctrl *TrustdServiceConfigController) Outputs() []controller.Output {
	return []controller.Output{
		{
			Type: runtime.TrustdServiceConfigType,
			Kind: controller.OutputExclusive,
		},
	}
}

// Run implements controller.Controller interface.
func (ctrl *TrustdServiceConfigController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.EventCh():
		}

		routed, err := safe.ReaderGetByID[*network.NodeAddress](ctx, r, network.NodeAddressRoutedID)
		if err != nil {
			if state.IsNotFoundError(err) {
				// node addresses are not known yet, wait: the config is not published until they are,
				// so trustd never starts with an empty address list
				continue
			}

			return fmt.Errorf("error getting routed node addresses: %w", err)
		}

		listenAddresses := trustdListenAddresses(routed.TypedSpec().IPs())

		if err = safe.WriterModify(ctx, r, runtime.NewTrustdServiceConfig(), func(cfg *runtime.TrustdServiceConfig) error {
			cfg.TypedSpec().ListenAddresses = listenAddresses

			return nil
		}); err != nil {
			return fmt.Errorf("error updating trustd service config: %w", err)
		}

		r.ResetRestartBackoff()
	}
}

// trustdListenAddresses returns the list of the addresses trustd should listen on.
//
// Loopback addresses are not part of the node addresses, but are always required:
// the trustd health check connects via the loopback address.
func trustdListenAddresses(routed []netip.Addr) []string {
	addresses := make([]string, 0, len(routed)+2)

	addresses = append(addresses, netip.AddrFrom4([4]byte{127, 0, 0, 1}).String(), netip.IPv6Loopback().String())

	for _, ip := range routed {
		addresses = append(addresses, ip.String())
	}

	return addresses
}
