package config

import (
	"io"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

var downwardAPI = map[string]string{"NODE_NAME": "node-1", "POD_NAMESPACE": "kube-system", "HOST_IP": "192.0.2.1"}

func TestDefaults(t *testing.T) {
	c, err := Parse([]string{"--floating-ip-selector=role=ingress"}, env(downwardAPI), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.NodeName != "node-1" || c.LeaseNamespace != "kube-system" || c.HostIP != "192.0.2.1" {
		t.Fatalf("downward API values not used: %+v", c)
	}
	if c.LeaseDuration != 6*time.Second || c.RenewDeadline != 4*time.Second || c.RetryPeriod != time.Second {
		t.Fatalf("unexpected leader election defaults: %+v", c)
	}
	if c.HealthUnhealthyAfter != 3 || c.HealthHealthyAfter != 5 || c.ReconcileInterval != 30*time.Second {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if !c.ReleaseOnCordon || c.TokenFile != "/var/run/secrets/hcloud/token" || c.Token != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestEnvironmentAndPrecedence(t *testing.T) {
	values := map[string]string{
		"FIP_HA_FLOATING_IPS":      "fip-a, 42",
		"FIP_HA_HEALTH_CHECK":      "http://:9000/ping,tcp://:443",
		"FIP_HA_LEASE_DURATION":    "15s",
		"FIP_HA_RENEW_DEADLINE":    "10s",
		"FIP_HA_RELEASE_ON_CORDON": "false",
		"FIP_HA_LOG_LEVEL":         "debug",
		"HCLOUD_TOKEN":             "from-env",
	}
	for k, v := range downwardAPI {
		values[k] = v
	}
	c, err := Parse([]string{"--log-level=warn", "--health-http-status=200,204"}, env(values), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.FloatingIPs) != 2 || c.FloatingIPs[0] != "fip-a" || c.FloatingIPs[1] != "42" {
		t.Fatalf("unexpected floating IPs: %q", c.FloatingIPs)
	}
	if len(c.HealthChecks) != 2 || c.LeaseDuration != 15*time.Second || c.ReleaseOnCordon {
		t.Fatalf("environment not applied: %+v", c)
	}
	if c.LogLevel != "warn" {
		t.Fatalf("the flag must win over the environment, got %q", c.LogLevel)
	}
	if len(c.HealthHTTPStatus) != 2 || c.HealthHTTPStatus[1] != 204 {
		t.Fatalf("unexpected status codes: %v", c.HealthHTTPStatus)
	}
	if c.Token != "from-env" || c.TokenFile != "" {
		t.Fatalf("HCLOUD_TOKEN not used: file %q", c.TokenFile)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string][]string{
		"one of --floating-ip-selector":    {},
		"exclude each other":               {"--floating-ip-selector=a", "--floating-ips=b"},
		"--lease-duration":                 {"--floating-ips=b", "--lease-duration=3s"},
		"--renew-deadline":                 {"--floating-ips=b", "--renew-deadline=1s"},
		"whole number of seconds":          {"--floating-ips=b", "--lease-duration=4500ms"},
		"--health-unhealthy-after":         {"--floating-ips=b", "--health-unhealthy-after=0"},
		"--log-format":                     {"--floating-ips=b", "--log-format=xml"},
		"not an HTTP status code":          {"--floating-ips=b", "--health-http-status=ok"},
		"unexpected argument":              {"--floating-ips=b", "extra"},
		"--reconcile-interval":             {"--floating-ips=b", "--reconcile-interval=10ms"},
		"flag provided but not defined":    {"--nope"},
		"environment variable FIP_HA_LEAS": nil, // handled below
	}
	for want, args := range cases {
		getenv := env(downwardAPI)
		if args == nil {
			getenv = env(map[string]string{"FIP_HA_LEASE_DURATION": "soon"})
			args = []string{"--floating-ips=b"}
		}
		_, err := Parse(args, getenv, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("args %v: expected an error containing %q, got %v", args, want, err)
		}
	}

	if _, err := Parse([]string{"--floating-ips=b"}, env(nil), io.Discard); err == nil ||
		!strings.Contains(err.Error(), "NODE_NAME") || !strings.Contains(err.Error(), "POD_NAMESPACE") {
		t.Errorf("expected errors about the node name and the namespace, got %v", err)
	}
	if c, err := Parse([]string{"--version"}, env(nil), io.Discard); err != nil || !c.ShowVersion {
		t.Errorf("--version must work without any other configuration: %v", err)
	}
}

func TestRateLimitReserveAndAddressFamilyCheck(t *testing.T) {
	c, err := Parse([]string{"--floating-ip-selector=role=ingress"}, env(downwardAPI), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimitReserve != 300 || !c.CheckAddressFamilies {
		t.Fatalf("unexpected defaults: %+v", c)
	}

	values := map[string]string{"FIP_HA_RATE_LIMIT_RESERVE": "100", "FIP_HA_CHECK_ADDRESS_FAMILIES": "false"}
	for k, v := range downwardAPI {
		values[k] = v
	}
	c, err = Parse([]string{"--floating-ip-selector=role=ingress"}, env(values), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimitReserve != 100 || c.CheckAddressFamilies {
		t.Fatalf("environment not used: %+v", c)
	}

	// The name used before 0.1.0-beta.1 is gone on purpose.
	if _, err := Parse([]string{"--floating-ip-selector=role=ingress", "--ratelimit-reserve=100"}, env(downwardAPI), io.Discard); err == nil {
		t.Fatal("the old flag name is still accepted")
	}
}
