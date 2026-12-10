// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

//go:build integration_api

package api

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"

	"github.com/siderolabs/talos/pkg/machinery/client"
	configcontainer "github.com/siderolabs/talos/pkg/machinery/config/config"
	containercfg "github.com/siderolabs/talos/pkg/machinery/config/types/container"
	"github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/siderolabs/talos/pkg/machinery/resources/containers"
)

const (
	// runscProbeTimeout is how long a probe waits for a container to show the outcome it is looking for.
	runscProbeTimeout = 90 * time.Second

	// runscRejected is the outcome of a case the config validation refuses before anything runs.
	runscRejected = "REJECTED by validation"
)

// TestRuntimeRunscCompatibility is a spike, not a regression test: it records what a runsc container
// can actually do for each feature which validation currently refuses under runsc, so the decision
// which of them to support rests on observation.
//
// It never fails on a feature's outcome, only on a failure of the test itself. Every case is applied
// and, if the config is accepted, observed; the outcomes are logged as a table at the end.
//
// While ContainerConfigV1Alpha1.ValidateRuntime rejects these combinations every case is recorded as
// rejected. To observe the sandbox itself, run it against a build in which ValidateRuntime returns
// nil for runsc.
//
// Unlike its neighbours it does not skip in short mode: the extensions job, the only one with the gvisor
// extension, runs in short mode.
//
// Skipped on nodes without the gvisor extension, which only the extensions job installs.
func (suite *ContainersSuite) TestRuntimeRunscCompatibility() {
	nodes := suite.nodesByExtension(constants.ContainerRuntimeRunscExtension, true)
	if len(nodes) == 0 {
		suite.T().Skipf("skipping as no node has the %s extension", constants.ContainerRuntimeRunscExtension)
	}

	node := nodes[0]

	version, err := suite.Client.Version(client.WithNode(suite.ctx, node))
	suite.Require().NoError(err)

	tag := version.Messages[0].GetVersion().GetTag()
	suite.Require().NotEmpty(tag)

	// The host's loopback is shared with everything else on the node: pick the port of the host-network
	// health check from a range nothing in Talos listens on.
	hostPort := 40000 + rand.Intn(10000)

	cases := []runscCase{
		{
			name:    "network-host",
			feature: "network.mode: host",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.shellContainer(name,
					"echo IFACES=$(grep -o '^[^:]*:' /proc/net/dev | tr -d ' :' | tr '\\n' ',')END; "+
						"if [ \"$(wc -l < /proc/net/route)\" -le 1 ]; then echo NO-ROUTES; else echo HAS-ROUTES; fi; "+
						"grep -q nameserver /etc/resolv.conf 2>/dev/null && echo RESOLV=present || echo RESOLV=absent; "+
						parkCommand)
				doc.NetworkConfig = &containercfg.ContainerNetwork{NetworkMode: configcontainer.ContainerNetworkModeHost}

				return doc
			},
			observe: func(ctx context.Context, name string) string {
				hostOnly := suite.hostOnlyInterfaces(ctx)

				logs, ok := suite.observeLog(ctx, name, "RESOLV=present", "RESOLV=absent")
				if !ok {
					return logs
				}

				shared := slices.ContainsFunc(hostOnly, func(iface string) bool { return strings.Contains(logs, iface+",") })

				return fmt.Sprintf("sees host interfaces: %t, routes: %t, host resolv.conf: %t",
					shared, strings.Contains(logs, "HAS-ROUTES"), strings.Contains(logs, "RESOLV=present"))
			},
		},
		{
			name:    "healthcheck-own-netns",
			feature: "lifecycle.healthCheck, default network mode",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.socatContainer(name, httpServerCommand(0))
				doc.LifecycleConfig = &containercfg.ContainerLifecycle{
					HealthCheckConfig: &containercfg.ContainerHealthCheck{
						HTTPCheck:     &containercfg.ContainerHTTPHealthCheck{CheckPort: healthCheckPort, CheckPath: "/healthz"},
						CheckInterval: 2 * time.Second,
					},
				}

				return doc
			},
			observe: suite.observeHealth,
		},
		{
			name:    "healthcheck-host-netns",
			feature: "lifecycle.healthCheck, network.mode: host",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.socatContainer(name, httpServerCommandOn("127.0.0.1", hostPort, 0))
				doc.NetworkConfig = &containercfg.ContainerNetwork{NetworkMode: configcontainer.ContainerNetworkModeHost}
				doc.LifecycleConfig = &containercfg.ContainerLifecycle{
					HealthCheckConfig: &containercfg.ContainerHealthCheck{
						HTTPCheck:     &containercfg.ContainerHTTPHealthCheck{CheckPort: uint16(hostPort), CheckPath: "/healthz"}, //nolint:gosec // Below 50000.
						CheckInterval: 2 * time.Second,
					},
				}

				return doc
			},
			observe: suite.observeHealth,
		},
		{
			name:    "machined-socket-visible",
			feature: "security.machinedAccess: the socket is mounted",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.shellContainer(name,
					fmt.Sprintf("if [ -S %s ]; then echo SOCKET_OK; else echo SOCKET_MISSING; fi; %s", constants.MachineSocketPath, parkCommand))
				doc.SecurityConfig = &containercfg.ContainerSecurity{SecurityMachinedAccess: true}

				return doc
			},
			observe: func(ctx context.Context, name string) string {
				logs, ok := suite.observeLog(ctx, name, "SOCKET_OK", "SOCKET_MISSING")
				if !ok {
					return logs
				}

				return "socket mounted: " + fmt.Sprint(strings.Contains(logs, "SOCKET_OK"))
			},
		},
		{
			name:    "machined-socket-connect",
			feature: "security.machinedAccess: connect() and an API call over the socket",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.socatContainer(name, suite.machinedAPICallScript(tag))
				doc.SecurityConfig = &containercfg.ContainerSecurity{SecurityMachinedAccess: true}

				return doc
			},
			observe: func(ctx context.Context, name string) string {
				logs, ok := suite.observeLog(ctx, name, "CALL_DONE")
				if !ok {
					return logs
				}

				// A denial lets connect() succeed and fails the call, so the two are told apart by the tag.
				return fmt.Sprintf("API call admitted: %t", strings.Contains(logs, tag))
			},
		},
		{
			name:    "privileged",
			feature: "security.profile: privileged",
			build: func(name string) *containercfg.ContainerConfigV1Alpha1 {
				doc := suite.shellContainer(name, "echo CAPEFF=$(grep CapEff /proc/self/status | cut -f2); "+parkCommand)
				doc.SecurityConfig = &containercfg.ContainerSecurity{SecurityProfile: configcontainer.ContainerSecurityProfilePrivileged}

				return doc
			},
			observe: func(ctx context.Context, name string) string {
				logs, ok := suite.observeLog(ctx, name, "CAPEFF=")
				if !ok {
					return logs
				}

				// What the capabilities mean inside the sandbox, not on the host: they are the sandbox kernel's.
				return strings.TrimSpace(logs)
			},
		},
		// Devices are not probed: the only device a container can be handed is a raw volume, which needs
		// a user disk and gVisor has no driver to expose a host block device. Confirm by reading the
		// gVisor documentation, or add a case once there is a device kind worth probing.
	}

	outcomes := make([]string, 0, len(cases))

	for _, tc := range cases {
		suite.Run(tc.name, func() {
			ctx, name := suite.setupContainerOn("runsc-"+tc.name, node)

			doc := tc.build(name)
			doc.ContainerRuntimeName = configcontainer.ContainerRuntimeRunsc

			var outcome string

			if err := suite.applyContainersError(ctx, doc); err != nil {
				outcome = runscRejected + ": " + err.Error()
				if !strings.Contains(err.Error(), "runtime runsc is not compatible") {
					suite.Require().NoError(err, "the config was refused for a reason other than its runtime")
				}
			} else {
				outcome = tc.observe(ctx, name)
			}

			suite.T().Logf("runsc compatibility %q (%s): %s", tc.name, tc.feature, outcome)

			outcomes = append(outcomes, fmt.Sprintf("%-24s %-62s %s", tc.name, tc.feature, outcome))
		})
	}

	suite.T().Logf("runsc compatibility matrix on %s:\n%s", node, strings.Join(outcomes, "\n"))
}

// runscCase is a feature to try under runsc.
type runscCase struct {
	name    string
	feature string
	// build returns the container document, without the runtime.
	build func(name string) *containercfg.ContainerConfigV1Alpha1
	// observe reports what the container did once its config was accepted.
	observe func(ctx context.Context, name string) string
}

// observeLog waits for the log of the container to contain one of wants, and returns it.
//
// Unlike assertContainerLogged it gives up quietly: it returns a description of what the container
// was doing instead, as the outcome of a case which does not work.
func (suite *ContainersSuite) observeLog(ctx context.Context, name string, wants ...string) (string, bool) {
	deadline := time.Now().Add(runscProbeTimeout)

	for time.Now().Before(deadline) {
		if logs, err := suite.readContainerLog(ctx, name); err == nil {
			for _, want := range wants {
				if strings.Contains(logs, want) {
					return logs, true
				}
			}
		}

		if newest := suite.lookupNewestInstance(ctx, name); newest != nil && newest.TypedSpec().Phase == containers.ContainerInstancePhaseFailed {
			return "FAILED TO START: " + suite.describeNewestInstance(ctx, name), false
		}

		select {
		case <-ctx.Done():
			return "CANCELED", false
		case <-time.After(time.Second):
		}
	}

	return "NO OUTPUT within " + runscProbeTimeout.String() + ": " + suite.describeNewestInstance(ctx, name), false
}

// observeHealth waits for the health check of the container to decide, and reports the outcome.
func (suite *ContainersSuite) observeHealth(ctx context.Context, name string) string {
	deadline := time.Now().Add(runscProbeTimeout)

	last := "no health status reported"

	for time.Now().Before(deadline) {
		newest := suite.lookupNewestInstance(ctx, name)
		if newest != nil {
			if newest.TypedSpec().Phase == containers.ContainerInstancePhaseFailed {
				return "FAILED TO START: " + suite.describeNewestInstance(ctx, name)
			}

			status, err := safe.StateGetByID[*containers.ContainerHealthStatus](ctx, suite.Client.State(), newest.Metadata().ID())
			if err == nil {
				if status.TypedSpec().Healthy {
					return "healthy"
				}

				last = fmt.Sprintf("unhealthy: %q", status.TypedSpec().Message)
			}
		}

		select {
		case <-ctx.Done():
			return "CANCELED"
		case <-time.After(time.Second):
		}
	}

	return "never became healthy, " + last
}
