// Package config parses the command line flags and environment variables of hcloud-fip-ha.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// EnvPrefix is the prefix of the environment variable that belongs to a flag: --lease-name is FIP_HA_LEASE_NAME.
const EnvPrefix = "FIP_HA_"

// Config is the complete configuration of the agent.
type Config struct {
	ShowVersion bool

	// Floating IPs (FR-6). Exactly one of the two is set.
	FloatingIPSelector string
	FloatingIPs        []string

	// Identity.
	NodeName       string
	HostIP         string
	LeaseName      string
	LeaseNamespace string

	// Health checks (FR-3, FR-4).
	HealthChecks         []string
	HealthInterval       time.Duration
	HealthTimeout        time.Duration
	HealthUnhealthyAfter int
	HealthHealthyAfter   int
	HealthHTTPStatus     []int

	// Leader election (FR-2).
	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration

	// Assignment (FR-5, FR-8, FR-9, FR-10).
	ReconcileInterval time.Duration
	HandoverTimeout   time.Duration
	ReleaseOnCordon   bool
	RateLimitReserve  int
	// CheckAddressFamilies: see agent.Config.
	CheckAddressFamilies bool

	// Hetzner API.
	TokenFile      string
	Token          string
	HCloudEndpoint string

	// Operation.
	ListenAddress string
	LogLevel      string
	LogFormat     string
	Kubeconfig    string
}

// listValue is a flag that can be repeated and takes comma separated values.
type listValue struct{ values *[]string }

func (l listValue) String() string {
	if l.values == nil {
		return ""
	}
	return strings.Join(*l.values, ",")
}

func (l listValue) Set(s string) error {
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*l.values = append(*l.values, part)
		}
	}
	return nil
}

// Parse reads the configuration from args (without the program name) and the environment. A flag given on the
// command line wins over its environment variable. Usage and errors of the flag package go to output.
func Parse(args []string, getenv func(string) string, output io.Writer) (*Config, error) {
	c := &Config{}
	var httpStatus []string

	fs := flag.NewFlagSet("hcloud-fip-ha", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.BoolVar(&c.ShowVersion, "version", false, "Print the version and exit.")

	fs.StringVar(&c.FloatingIPSelector, "floating-ip-selector", "",
		"Hetzner label selector for the Floating IPs of the group, e.g. \"role=ingress\".")
	fs.Var(listValue{&c.FloatingIPs}, "floating-ips",
		"Names or IDs of the Floating IPs of the group, comma separated. Alternative to --floating-ip-selector.")

	fs.StringVar(&c.NodeName, "node-name", "", "Name of the node this agent runs on. Default: $NODE_NAME.")
	fs.StringVar(&c.HostIP, "host-ip", "", "Address of the node, used by health checks without a host. Default: $HOST_IP.")
	fs.StringVar(&c.LeaseName, "lease-name", "hcloud-fip-ha", "Name of the Lease used for leader election.")
	fs.StringVar(&c.LeaseNamespace, "lease-namespace", "", "Namespace of the Lease. Default: $POD_NAMESPACE.")

	fs.Var(listValue{&c.HealthChecks}, "health-check",
		"Health check against the own node, repeatable: http://:PORT/PATH, https://:PORT/PATH, "+
			"https+insecure://:PORT/PATH or tcp://:PORT. Without a host the address of the node is used. "+
			"Without any check the node always counts as healthy.")
	fs.DurationVar(&c.HealthInterval, "health-interval", time.Second, "Time between two rounds of health checks.")
	fs.DurationVar(&c.HealthTimeout, "health-timeout", time.Second, "Timeout of a single health check.")
	fs.IntVar(&c.HealthUnhealthyAfter, "health-unhealthy-after", 3, "Failed rounds in a row until the node counts as unhealthy.")
	fs.IntVar(&c.HealthHealthyAfter, "health-healthy-after", 5, "Passed rounds in a row until the node counts as healthy.")
	fs.Var(listValue{&httpStatus}, "health-http-status",
		"HTTP status codes that count as a pass, comma separated. Default: any 2xx.")

	fs.DurationVar(&c.LeaseDuration, "lease-duration", 6*time.Second, "Time after which a lease that is not renewed can be taken over.")
	fs.DurationVar(&c.RenewDeadline, "renew-deadline", 4*time.Second, "Time after which the leader gives up if it cannot renew the lease.")
	fs.DurationVar(&c.RetryPeriod, "retry-period", time.Second, "Time between two attempts to acquire or renew the lease.")

	fs.DurationVar(&c.ReconcileInterval, "reconcile-interval", 30*time.Second, "How often the leader checks the assignment of the Floating IPs.")
	fs.DurationVar(&c.HandoverTimeout, "handover-timeout", 10*time.Second,
		"How long a leader that shuts down waits for another node to take over the Floating IPs.")
	fs.BoolVar(&c.ReleaseOnCordon, "release-on-cordon", true, "Give up the lease while the node is cordoned.")
	fs.IntVar(&c.RateLimitReserve, "rate-limit-reserve", 300,
		"Reconcile less often while fewer Hetzner API requests than this remain in the rate limit window.")
	fs.BoolVar(&c.CheckAddressFamilies, "check-address-families", true,
		"Stay out of the election while the server has no public primary address of an address family "+
			"(IPv4, IPv6) that the group of Floating IPs uses.")

	fs.StringVar(&c.TokenFile, "token-file", "",
		"File with the Hetzner Cloud API token. Read for every request. Default: $HCLOUD_TOKEN if set, "+
			"otherwise /var/run/secrets/hcloud/token.")
	fs.StringVar(&c.HCloudEndpoint, "hcloud-endpoint", "", "Hetzner Cloud API endpoint. Only for tests.")

	fs.StringVar(&c.ListenAddress, "listen-address", ":8080", "Address for /healthz, /readyz and /metrics.")
	fs.StringVar(&c.LogLevel, "log-level", "info", "Log level: debug, info, warn or error.")
	fs.StringVar(&c.LogFormat, "log-format", "json", "Log format: json or text.")
	fs.StringVar(&c.Kubeconfig, "kubeconfig", "", "Path to a kubeconfig. Default: in-cluster configuration.")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	// Flags that were not given on the command line fall back to their environment variable.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		name := EnvPrefix + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if value := getenv(name); value != "" && !given[f.Name] {
			if err := f.Value.Set(value); err != nil {
				envErr = errors.Join(envErr, fmt.Errorf("environment variable %s: %w", name, err))
			}
		}
	})
	if envErr != nil {
		return nil, envErr
	}

	// Values the Helm chart passes through the downward API.
	if c.NodeName == "" {
		c.NodeName = getenv("NODE_NAME")
	}
	if c.HostIP == "" {
		c.HostIP = getenv("HOST_IP")
	}
	if c.LeaseNamespace == "" {
		c.LeaseNamespace = getenv("POD_NAMESPACE")
	}
	if c.TokenFile == "" {
		if c.Token = getenv("HCLOUD_TOKEN"); c.Token == "" {
			c.TokenFile = "/var/run/secrets/hcloud/token"
		}
	}

	for _, s := range httpStatus {
		code, err := strconv.Atoi(s)
		if err != nil || code < 100 || code > 599 {
			return nil, fmt.Errorf("--health-http-status: %q is not an HTTP status code", s)
		}
		c.HealthHTTPStatus = append(c.HealthHTTPStatus, code)
	}

	if c.ShowVersion {
		return c, nil
	}
	return c, c.validate()
}

func (c *Config) validate() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	switch {
	case c.FloatingIPSelector == "" && len(c.FloatingIPs) == 0:
		fail("one of --floating-ip-selector and --floating-ips is required")
	case c.FloatingIPSelector != "" && len(c.FloatingIPs) > 0:
		fail("--floating-ip-selector and --floating-ips exclude each other")
	}
	if c.NodeName == "" {
		fail("--node-name or $NODE_NAME is required")
	}
	if c.LeaseName == "" {
		fail("--lease-name must not be empty")
	}
	if c.LeaseNamespace == "" {
		fail("--lease-namespace or $POD_NAMESPACE is required")
	}

	if c.HealthInterval <= 0 || c.HealthTimeout <= 0 {
		fail("--health-interval and --health-timeout must be positive")
	}
	if c.HealthUnhealthyAfter < 1 || c.HealthHealthyAfter < 1 {
		fail("--health-unhealthy-after and --health-healthy-after must be at least 1")
	}

	// The same conditions as in client-go, checked here to give a readable message.
	if c.RetryPeriod <= 0 {
		fail("--retry-period must be positive")
	}
	if c.LeaseDuration <= c.RenewDeadline {
		fail("--lease-duration (%s) must be greater than --renew-deadline (%s)", c.LeaseDuration, c.RenewDeadline)
	}
	if float64(c.RenewDeadline) <= 1.2*float64(c.RetryPeriod) {
		fail("--renew-deadline (%s) must be greater than 1.2 times --retry-period (%s)", c.RenewDeadline, c.RetryPeriod)
	}
	// Kubernetes stores the lease duration in whole seconds. Anything else would be rounded down silently,
	// and a duration below one second would make the lease count as expired right away.
	if c.LeaseDuration < time.Second || c.LeaseDuration%time.Second != 0 {
		fail("--lease-duration (%s) must be a whole number of seconds, at least 1s", c.LeaseDuration)
	}

	if c.ReconcileInterval < time.Second {
		fail("--reconcile-interval must be at least 1s")
	}
	if c.HandoverTimeout < 0 {
		fail("--handover-timeout must not be negative")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		fail("--log-level must be debug, info, warn or error")
	}
	switch c.LogFormat {
	case "json", "text":
	default:
		fail("--log-format must be json or text")
	}
	return errors.Join(errs...)
}
