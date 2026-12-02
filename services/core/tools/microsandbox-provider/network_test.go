package main

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/services/core/internal/sandbox"
	sdk "github.com/superradcompany/microsandbox/sdk/go"
)

func rules(t *testing.T, egress sandbox.Egress) (string, string) {
	t.Helper()
	var report bytes.Buffer
	n, err := egressNetwork(context.Background(), "https://172.29.144.1:24443", egress, &report)
	if err != nil {
		t.Fatal(err)
	}
	// Restore takes the config as is and accepts only rules and defaults.
	if want := (sdk.NetworkConfig{DefaultEgress: sdk.PolicyActionDeny, DefaultIngress: sdk.PolicyActionDeny, Rules: n.Rules}); !reflect.DeepEqual(*n, want) {
		t.Fatalf("config carries more than rules and defaults: %+v", n)
	}
	var lines []string
	for _, r := range n.Rules {
		lines = append(lines, fmt.Sprintf("%s %s %s %s", r.Action, r.Destination, r.Protocol, r.Port))
	}
	return strings.Join(lines, "\n"), report.String()
}

const head = "allow host udp 53\n" +
	"allow host tcp 53\n" +
	"deny loopback  \n" +
	"deny link-local  \n" +
	"deny metadata  \n" +
	"deny host  \n" +
	"deny * udp 53\n" +
	"deny * tcp 53\n" +
	"allow 172.29.144.1 tcp 24443\n"

func TestDefaultPolicyRules(t *testing.T) {
	got, _ := rules(t, sandbox.Egress{Public: true, Endpoints: []string{"api.openai.com:443"}})
	if want := head + "allow public  \ndeny private  "; got != want {
		t.Fatalf("rules:\n%s", got)
	}
}

// Cap names are port-less allows before "deny private", "*.apex" as every
// name below the apex; an Endpoint is limited to its port, a private IP
// literal is dropped, a bad one is reported.
func TestNotPublicRules(t *testing.T) {
	got, report := rules(t, sandbox.Egress{PrivateDomains: []string{"gitlab.example.com", "*.corp.example"}, Domains: []string{"pypi.org"},
		Endpoints: []string{"models.example.com:8443", "203.0.113.9:8000", "10.1.2.3:8000", "bad host:1"}})
	want := head + "allow gitlab.example.com  \n" +
		"allow subdomain=corp.example  \n" +
		"deny private  \n" +
		"allow models.example.com tcp 8443\n" +
		"allow 203.0.113.9 tcp 8000\n" +
		"allow pypi.org  "
	if got != want || report != "unsupported bad host:1\n" {
		t.Fatalf("rules:\n%s\nreport %q", got, report)
	}
}
