package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/nftables"
	"github.com/spf13/viper"
)

type Config struct {
	NFT struct {
		Table  string
		Family string
		Set    string
	}
	Refreshinterval time.Duration
	Entries         []HostConfig `mapstructure:"entries"`
}

type HostConfig struct {
	Name      string   `mapstructure:"name"`
	Hostnames []string `mapstructure:"hostname"`
}

type HostIP struct {
	Name     string
	Hostname string
	IP       net.IP
}

var (
	lastHostnames []HostConfig
	lastHostIPs   []HostIP
	cfgLock       sync.RWMutex
	currentCfg    *Config
)

func main() {
	configPath := flag.String("config", "/etc/nftdnsd.yaml", "Path to YAML configuration file")
	flag.Parse()
	viper.SetConfigFile(*configPath)
	viper.SetConfigType("yaml")

	var err error
	currentCfg, err = loadConfig(*configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	processConfig(currentCfg)

	viper.WatchConfig()
	viper.OnConfigChange(func(e fsnotify.Event) {
		log.Printf("Config file %s changed, reloading...", e.Name)

		newCfg, err := loadConfig(*configPath)
		if err != nil {
			log.Printf("Failed to reload config: %v", err)
			return
		}

		cfgLock.Lock()
		currentCfg = newCfg
		cfgLock.Unlock()

		processConfig(newCfg)
	})

	if currentCfg.Refreshinterval <= 0 {
		log.Fatalf("No refresh interval set")
	}
	log.Printf("Performing DNS refresh at %s interval\n", currentCfg.Refreshinterval)

	for {
		cfgLock.RLock()
		cfg := currentCfg
		cfgLock.RUnlock()

		if cfg != nil {
			log.Printf("Performing periodic DNS refresh")
			processConfig(cfg)
		}

		time.Sleep(currentCfg.Refreshinterval)
	}
}

// loadConfig reads and unmarshals the configuration from the specified path.
func loadConfig(path string) (*Config, error) {
	if err := viper.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := viper.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	return &cfg, nil
}

// processConfig processes the given configuration, resolving hostnames and updating nftables as needed.
func processConfig(cfg *Config) {
	for _, h := range cfg.Entries {
		if !containsHostEntry(lastHostnames, h) {
			log.Printf("New hostname detected in config: %s %s", h.Name, h.Hostnames)
		}
	}
	lastHostnames = slices.Clone(cfg.Entries)

	hostIPs := resolveHostnames(cfg.Entries)
	log.Printf("Resolved %d IPs for %d hostnames", len(hostIPs), len(cfg.Entries))

	added, removed := diffHostIPs(lastHostIPs, hostIPs)
	if len(added) == 0 && len(removed) == 0 {
		log.Printf("ACL unchanged, skipping nftables update")
		return
	}

	if err := updateNFTSet(cfg, hostIPs); err != nil {
		log.Printf("nft update failed: %v", err)
	} else {
		log.Printf("Updated nft set %s/%s with %d IPs", cfg.NFT.Table, cfg.NFT.Set, len(hostIPs))
	}
}

// updateNFTSet updates the specified nftables set with the provided host IPs.
func updateNFTSet(cfg *Config, hostIPs []HostIP) error {
	conn := &nftables.Conn{}

	var family nftables.TableFamily
	switch cfg.NFT.Family {
	case "ip":
		family = nftables.TableFamilyIPv4
	case "ip6":
		family = nftables.TableFamilyIPv6
	case "inet":
		family = nftables.TableFamilyINet
	default:
		return fmt.Errorf("unsupported family: %s", cfg.NFT.Family)
	}

	table := &nftables.Table{Name: cfg.NFT.Table, Family: family}
	conn.AddTable(table)

	set, err := findOrCreateSet(conn, cfg, table)
	if err != nil {
		return err
	}

	added, removed := diffHostIPs(lastHostIPs, hostIPs)
	for _, h := range added {
		log.Printf("Adding IP %s for hostname %s", h.IP, h.Hostname)
	}
	for _, h := range removed {
		log.Printf("Removing IP %s for hostname %s", h.IP, h.Hostname)
	}

	if len(added) == 0 && len(removed) == 0 {
		return nil
	}

	// Delete old elements, then add new
	if len(lastHostIPs) > 0 {
		if err := conn.SetDeleteElements(set, makeSetElements(lastHostIPs)); err != nil {
			log.Printf("Warning: failed to delete old elements: %v", err)
		}
	}
	if err := conn.SetAddElements(set, makeSetElements(hostIPs)); err != nil {
		return fmt.Errorf("add elements: %w", err)
	}
	if err := conn.Flush(); err != nil {
		return fmt.Errorf("flush changes: %w", err)
	}

	lastHostIPs = hostIPs
	return nil
}

// containsHostEntry checks if a HostConfig is present in a list of HostConfigs.
func containsHostEntry(list []HostConfig, item HostConfig) bool {
	for _, a := range list {
		if a.Name == item.Name && slices.Equal(a.Hostnames, item.Hostnames) {
			return true
		}
	}
	return false
}

// resolveHostnames resolves the hostnames to their corresponding IP addresses.
func resolveHostnames(hosts []HostConfig) []HostIP {
	var hostIPs []HostIP
	for _, h := range hosts {
		for _, hostname := range h.Hostnames {
			addrs, err := net.LookupIP(hostname)
			if err != nil {
				log.Printf("Failed to resolve %s: %v", hostname, err)
				continue
			}
			for _, a := range addrs {
				if ipv4 := a.To4(); ipv4 != nil {
					hostIPs = append(hostIPs, HostIP{Name: h.Name, Hostname: hostname, IP: ipv4})
				}
			}
		}
	}
	return hostIPs
}

// containsHostIP checks if a HostIP is present in a list of HostIPs.
func containsHostIP(list []HostIP, item HostIP) bool {
	for _, a := range list {
		if a.IP.Equal(item.IP) && a.Hostname == item.Hostname && a.Name == item.Name {
			return true
		}
	}
	return false
}

// diffHostIPs returns the added and removed HostIPs between two slices.
func diffHostIPs(old, new []HostIP) (added, removed []HostIP) {
	for _, n := range new {
		if !containsHostIP(old, n) {
			added = append(added, n)
		}
	}
	for _, o := range old {
		if !containsHostIP(new, o) {
			removed = append(removed, o)
		}
	}
	return
}

// makeSetElements converts a slice of HostIP to a slice of nftables.SetElement.
func makeSetElements(hostIPs []HostIP) []nftables.SetElement {
	elements := make([]nftables.SetElement, len(hostIPs))
	for i, h := range hostIPs {
		elements[i] = nftables.SetElement{Key: h.IP}
	}
	return elements
}

// findOrCreateSet finds an existing nftables set or creates it if it doesn't exist.
func findOrCreateSet(conn *nftables.Conn, cfg *Config, table *nftables.Table) (*nftables.Set, error) {
	sets, err := conn.GetSets(table)
	if err != nil {
		return nil, fmt.Errorf("list sets: %w", err)
	}
	for _, s := range sets {
		if s.Table.Name == cfg.NFT.Table && s.Name == cfg.NFT.Set {
			return s, nil
		}
	}

	set := &nftables.Set{
		Table:    table,
		Name:     cfg.NFT.Set,
		KeyType:  nftables.TypeIPAddr,
		DataType: nftables.TypeVerdict,
	}
	conn.AddSet(set, nil)
	if err := conn.Flush(); err != nil {
		return nil, fmt.Errorf("create set: %v", err)
	}
	return set, nil
}
