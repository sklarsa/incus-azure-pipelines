package pool

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var syslogHostRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)

// ValidateSyslogAddress validates an optional UDP syslog target of the form
// "host:port", "[ipv6]:port", or ":port" (empty host means the instance's
// default IPv4 gateway). An empty string is valid and disables forwarding.
func ValidateSyslogAddress(addr string) error {
	if addr == "" {
		return nil
	}
	if strings.TrimSpace(addr) != addr {
		return fmt.Errorf("syslog address %q must not contain leading or trailing whitespace", addr)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid syslog address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid syslog port %q in %q (must be 1-65535)", portStr, addr)
	}
	if host != "" {
		if _, err := netip.ParseAddr(host); err != nil && !syslogHostRe.MatchString(host) {
			return fmt.Errorf("invalid syslog host %q in %q", host, addr)
		}
	}
	return nil
}

type Config struct {
	// AgentCount is the number of agents to run on this node
	AgentCount int `json:"agentCount" validate:"required,min=1,max=64"`
	// AgentPrefix overrides the hostname used for Azure agent naming.
	// If not set, defaults to the machine's hostname.
	// Must be unique per host to avoid agent name collisions.
	AgentPrefix string `json:"agentPrefix,omitempty" validate:"omitempty,hostname"`
	// OfflineGracePeriod is how long an unassigned Azure agent must remain offline
	// with no local Agent.Worker before its instance is reaped. Default: 5m
	OfflineGracePeriod time.Duration `json:"offlineGracePeriod,omitempty" validate:"min=0" default:"5m" jsonschema:"type=string"`
	// Azure specific settings
	Azure AzureConfig `json:"azure" validate:"required"`
	// Incus specific settings
	Incus IncusConfig `json:"incus" validate:"required"`
	// Env is a map of environment variables to set when running the agent.
	Env map[string]string `json:"env,omitempty"`
	// SyslogAddress is an optional UDP syslog target ("host:port", "[ipv6]:port", or ":port")
	// to forward agent logs to in addition to /home/agent/azp-agent.log. When the host is
	// omitted (e.g. ":5514"), each instance resolves its default IPv4 gateway at runtime.
	// Forwarding is non-blocking and best-effort so missing or restarting listeners never
	// stall or fail agents.
	SyslogAddress string `json:"syslogAddress,omitempty" validate:"omitempty,syslog_addr"`
	// Name is the name of the Azure Devops pool to run agents for.
	// This is also used to name running containers.
	Name string `json:"name" validate:"required,hostname"`
}

type IncusConfig struct {
	// MaxCores specifies the max number of CPU cores each agent can use. For container pools it sets
	// limits.cpu.allowance as a hard CFS time-slice quota (<MaxCores*100>ms/100ms) without cpuset
	// pinning; for VM pools it sets limits.cpu as a hard vCPU count.
	MaxCores int `json:"maxCores,omitempty" validate:"min=0"`
	// MaxRamInGb specifies the max amount of RAM that each agent can use
	MaxRamInGb int `json:"maxRamInGb,omitempty" validate:"min=0"`
	// TmpfsSizeInGb specifies the maximum size of the tmpfs directory mounted to /tmp in each agent container.
	// Ignored for VM pools (VMs do not support tmpfs devices).
	TmpfsSizeInGb int `json:"tmpfsSizeInGb,omitempty" validate:"min=0"`
	// ProjectName is the name of the incus project used for Azure Pipelines Agent runners
	ProjectName string `json:"projectName,omitempty"`
	// Image is the Incus image alias to use for agent containers
	Image string `json:"image" validate:"required"`
	// VM, when true, runs agents as Incus virtual machines instead of system
	// containers. VMs have their own kernel, so nested Docker/kind work without
	// LXC hacks. Default: false (container).
	VM bool `json:"vm,omitempty"`
	// DiskSizeInGb sets the VM root disk size. Ignored for container pools
	// (containers share the host filesystem). Recommended for VM pools.
	DiskSizeInGb int `json:"diskSizeInGb,omitempty" validate:"min=0"`
	// StoragePool is the Incus storage pool used to size the VM root disk when
	// DiskSizeInGb is set on a VM pool. Leave empty to use Incus's default pool.
	StoragePool string `json:"storagePool,omitempty"`
	// StartupGracePeriod is how long to wait before considering an agent stale
	StartupGracePeriod time.Duration `json:"startupGracePeriod,omitempty"`
}

type AzureConfig struct {
	// PAT is an Azure Devops personal access token used for registering the agents
	PAT string `json:"pat" validate:"required"`
	// Url of the server. For example: https://dev.azure.com/myorganization or http://my-azure-devops-server:8080/tfs
	Url string `json:"url" validate:"required,url"`
}
