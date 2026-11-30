// SPDX-License-Identifier: AGPL-3.0-only
package alibaba_test

import (
	"context"
	"errors"
	"fmt"
	syncer "github.com/netriun/nexus/internal/sync"
	"net"
	"strings"
	"testing"

	"github.com/netriun/nexus/internal/providers"
	"github.com/netriun/nexus/internal/providerstest"
)

func TestNetworkRecordedResponses(t *testing.T) {
	account := providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba", Region: "cn-hangzhou"}
	t.Run("complete", func(t *testing.T) {
		adapter, replay := providerstest.Adapter(t, "alibaba")
		items, edges, err := adapter.List(t.Context(), account, "network", account.Region)
		if err != nil || len(items) != 8 {
			t.Fatalf("items=%d err=%v", len(items), err)
		}
		kinds := map[string]int{}
		relations := map[string]bool{}
		for _, item := range items {
			if item.AccountID != 42 || item.WorkspaceID != 17 || item.Provider != "alibaba" || item.Service != "network" || item.Region != account.Region || item.Summary["provider_type"] == "" || item.SeenAt.IsZero() {
				t.Fatalf("normalization: %+v", item)
			}
			kinds[item.Kind]++
		}
		if kinds["network"] != 2 || kinds["subnet"] != 2 || kinds["load_balancer"] != 4 {
			t.Fatalf("kinds: %v", kinds)
		}
		for _, edge := range edges {
			relations[edge.Relation] = true
			if edge.From.ProviderID == "10.0.0.1" || edge.From.ProviderID == "eni-one" {
				t.Fatal("non-instance backend treated as instance")
			}
		}
		for _, name := range []string{"in_network", "in_subnet", "uses_rule", "behind_lb"} {
			if !relations[name] {
				t.Fatalf("missing relation %s", name)
			}
		}
		if replay.Calls["DescribeVpcs"] != 2 {
			t.Fatal("VPC pagination not followed")
		}
	})
	for _, action := range []string{"DescribeVpcs", "DescribeVSwitches", "DescribeLoadBalancers", "ListLoadBalancers", "ListListeners", "ListRules", "ListServerGroupServers", "DescribeInstances", "DescribeLoadBalancerAttribute", "DescribeVServerGroups", "DescribeVServerGroupAttribute", "DescribeMasterSlaveServerGroups", "DescribeMasterSlaveServerGroupAttribute"} {
		t.Run(action+"_error", func(t *testing.T) {
			adapter, replay := providerstest.Adapter(t, "alibaba")
			replay.FailAction = action
			replay.FailPage = 1
			switch action {
			case "DescribeVpcs", "DescribeVSwitches", "DescribeLoadBalancers", "ListLoadBalancers", "ListListeners", "ListRules", "ListServerGroupServers", "DescribeInstances":
				replay.FailPage = 2
			}
			items, edges, err := adapter.List(t.Context(), account, "network", account.Region)
			if err == nil || items != nil || edges != nil {
				t.Fatalf("partial result: %v %v %v", items, edges, err)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		adapter, replay := providerstest.Adapter(t, "alibaba")
		replay.Empty = true
		items, edges, err := adapter.List(t.Context(), account, "network", account.Region)
		if err != nil || len(items) != 0 || len(edges) != 0 {
			t.Fatalf("empty collection: %v %v %v", items, edges, err)
		}
	})
	t.Run("repeated-token", func(t *testing.T) {
		adapter, replay := providerstest.Adapter(t, "alibaba")
		replay.RepeatAction = "ListLoadBalancers"
		items, edges, err := adapter.List(t.Context(), account, "network", account.Region)
		if err == nil || items != nil || edges != nil {
			t.Fatal("cyclic pagination accepted")
		}
	})

	t.Run("cancelled-page", func(t *testing.T) {
		adapter, replay := providerstest.Adapter(t, "alibaba")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		replay.Cancel = cancel
		replay.CancelAction = "DescribeVpcs"
		items, edges, err := adapter.List(ctx, account, "network", account.Region)
		if err == nil || items != nil || edges != nil {
			t.Fatal("cancelled collection returned partial data")
		}
	})
	t.Run("unsupported-region", func(t *testing.T) {
		adapter, _ := providerstest.Adapter(t, "alibaba")
		if _, _, err := adapter.List(t.Context(), account, "network", "*"); err == nil {
			t.Fatal("global network scope accepted")
		}
	})
	t.Run("get", func(t *testing.T) {
		adapter, _ := providerstest.Adapter(t, "alibaba")
		item, err := adapter.Get(t.Context(), account, "subnet", "subnet-1")
		if err != nil || item.ProviderID != "subnet-1" {
			t.Fatalf("Get: %+v %v", item, err)
		}
		_, err = adapter.Get(t.Context(), account, "network", "missing")
		if !errors.Is(err, providers.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestListedEndpointErrorsFailRegion(t *testing.T) {
	for _, tc := range []struct {
		action, code string
		page         int
	}{
		{"DescribeLoadBalancers", "ORDER.OPEND", 1},
		{"DescribeLoadBalancers", "OperationFailed.Endpoint", 1},
		{"DescribeLoadBalancers", "InvalidProduct.NotFound", 1},
		{"ListLoadBalancers", "InvalidProduct.NotFound", 1},
		{"DescribeLoadBalancers", "InvalidRegion.NotFound", 1},
		{"ListLoadBalancers", "InvalidRegion.NotFound", 1},
		{"DescribeVpcs", "InvalidProduct.NotFound", 1},
		{"ListLoadBalancers", "InvalidRegion.NotFound", 2},
		{"ListLoadBalancers", "UnsupportedRegion", 1},
		{"DescribeLoadBalancers", "ORDER.OPEND", 2},
		{"ListLoadBalancers", "UnsupportedRegion", 2},
		{"DescribeLoadBalancers", "Forbidden", 1},
		{"ListLoadBalancers", "Forbidden", 1},
		{"ListLoadBalancers", "ServiceUnavailable", 1},
		{"DescribeLoadBalancerAttribute", "ORDER.OPEND", 1},
		{"DescribeVpcs", "UnsupportedRegion", 1},
	} {
		t.Run(tc.action+"/"+tc.code+fmt.Sprint(tc.page), func(t *testing.T) {
			adapter, replay := providerstest.Adapter(t, "alibaba")
			replay.FailAction, replay.FailCode, replay.FailPage = tc.action, tc.code, tc.page
			items, edges, err := adapter.List(t.Context(), providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba"}, "network", "cn-hangzhou")
			if err == nil || items != nil || edges != nil {
				t.Fatalf("masked listed endpoint failure: items=%v edges=%v err=%v", items, edges, err)
			}
		})
	}
}

func TestRegionWithoutLoadBalancerEndpoint(t *testing.T) {
	for _, tc := range []struct{ region, missing, action string }{
		{"cn-huhehaote", "ALB", "ListLoadBalancers"},
		{"cn-north-2-gov-1", "CLB/SLB", "DescribeLoadBalancers"},
	} {
		t.Run(tc.region, func(t *testing.T) {
			adapter, replay := providerstest.AdapterInRegion(t, "alibaba", tc.region)
			// A request to an absent endpoint fails in the transport, not as a fabricated
			// successful provider response. It must never be attempted.
			replay.TransportError = &net.DNSError{Err: "no such host", IsNotFound: true}
			if tc.missing == "ALB" {
				replay.TransportErrorProduct = "alb"
			} else {
				replay.TransportErrorProduct = "slb"
			}
			items, edges, err := adapter.List(t.Context(), providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba"}, "network", tc.region)
			if err != nil || len(items) != 6 || len(edges) == 0 {
				t.Fatalf("region inventory: %d edges=%d err=%v", len(items), len(edges), err)
			}
			if replay.Calls[tc.action] != 0 {
				t.Fatalf("called unavailable %s", tc.missing)
			}
			kinds := map[string]int{}
			for _, item := range items {
				if item.Region != tc.region || item.Summary["provider_type"] == tc.missing {
					t.Fatalf("invalid regional item: %+v", item)
				}
				kinds[item.Kind]++
			}
			if kinds["network"] != 2 || kinds["subnet"] != 2 || kinds["load_balancer"] != 2 {
				t.Fatalf("lost offered products: %v", kinds)
			}
			if replay.Calls["DescribeVpcs"] != 2 || replay.Calls["DescribeVSwitches"] != 2 {
				t.Fatal("did not finish VPC/subnet pagination")
			}
		})
	}
}

func TestListedEndpointTransportFailure(t *testing.T) {
	for _, product := range []string{"vpc", "slb", "alb"} {
		for _, failure := range []error{&net.DNSError{Err: "no such host", IsNotFound: true}, errors.New("connection refused")} {
			t.Run(product+"/"+failure.Error(), func(t *testing.T) {
				adapter, replay := providerstest.Adapter(t, "alibaba")
				replay.TransportErrorProduct, replay.TransportError = product, failure
				items, edges, err := adapter.List(t.Context(), providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba"}, "network", "cn-hangzhou")
				if err == nil || items != nil || edges != nil {
					t.Fatalf("masked listed endpoint failure: %v", err)
				}
			})
		}
	}
}

func TestNetworkPermissionErrors(t *testing.T) {
	for _, tc := range []struct{ action, code string }{
		{"DescribeVpcs", "Forbidden.RAM"}, {"DescribeVSwitches", "NoPermission"}, {"DescribeVpcs", "NotAuthorized"}, {"DescribeVpcs", "Forbidden.NoPermission"}, {"DescribeVpcs", "OperationFailed.NoPermission"}, {"DescribeVpcs", "NoPermission.CreateServiceLinkedRole"},
		{"DescribeLoadBalancers", "Forbidden"}, {"DescribeLoadBalancerAttribute", "Forbbiden.SubUser"}, {"DescribeLoadBalancers", "Forbidden.LcuToSpec"},
		{"ListLoadBalancers", "Forbidden.alb"}, {"ListLoadBalancers", "Forbidden.LoadBalancer"}, {"ListListeners", "Forbidden.Listener"}, {"ListRules", "Forbidden.Acl"}, {"ListServerGroupServers", "Forbidden.ServerGroup"}, {"ListLoadBalancers", "Forbidden.HealthCheckTemplate"}, {"ListLoadBalancers", "Forbidden.SecurityPolicy"},
	} {
		t.Run(tc.action+"/"+tc.code, func(t *testing.T) {
			adapter, replay := providerstest.Adapter(t, "alibaba")
			replay.FailAction, replay.FailCode, replay.FailPage = tc.action, tc.code, 1
			items, edges, err := adapter.List(t.Context(), providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba"}, "network", "cn-hangzhou")
			if err == nil || items != nil || edges != nil {
				t.Fatal("permission failure accepted partial inventory")
			}
			code, message := syncer.ComputeError(fmt.Errorf("collection: %w", err))
			if code != "NX-SYNC-AUTH" || message != "Cloud credentials or permissions were rejected. Check this account's access." {
				t.Fatalf("unsafe/wrong classification: %s %s", code, message)
			}
			if strings.Contains(message, "fixture") || strings.Contains(message, tc.code) {
				t.Fatal("provider error leaked into stored message")
			}
		})
	}
	for _, providerCode := range []string{"Forbidden.RiskControl", "Forbidden.Unknown", "ServiceUnavailable", "Throttling", "UnsupportedRegion"} {
		t.Run(providerCode, func(t *testing.T) {
			adapter, replay := providerstest.Adapter(t, "alibaba")
			replay.FailAction, replay.FailCode, replay.FailPage = "ListLoadBalancers", providerCode, 1
			_, _, err := adapter.List(t.Context(), providers.Account{WorkspaceID: 17, ID: 42, Provider: "alibaba"}, "network", "cn-hangzhou")
			code, _ := syncer.ComputeError(err)
			if err == nil || code != "NX-SYNC-PROVIDER" {
				t.Fatalf("nonpermission code misclassified: %s %v", code, err)
			}
		})
	}
}
