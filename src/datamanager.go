package main

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

type DroveConfig struct {
	Name        string
	Drove       []string `json:"-"`
	User        string   `json:"-"`
	Pass        string   `json:"-"`
	AccessToken string   `json:"-" toml:"access_token"`
	Realm       string
	RealmSuffix string `json:"-" toml:"realm_suffix"`
	RoutingTag  string `json:"-" toml:"routing_tag"`
	LeaderVHost string `json:"-" toml:"leader_vhost"`
}

// NamespaceData holds the data and metadata for each namespace
type NamespaceData struct {
	Drove       DroveConfig
	Leader      LeaderController
	Apps        map[string]App
	KnownVHosts Vhosts
	Timestamp   time.Time // Timestamp of creation or modification
}

type StaticConfig struct {
	Xproxy                                string
	ProxyPlatform                         string `json:"-" toml:"proxy_platform"`
	LeftDelimiter                         string `json:"-" toml:"left_delimiter"`
	RightDelimiter                        string `json:"-" toml:"right_delimiter"`
	NginxMaxFailsUpstream                 int    `json:"-" toml:"max_fails"`
	NginxFailTimeoutUpstream              string `json:"-" toml:"nginx_fail_timeout"`
	NginxSlowStartUpstream                string `json:"-" toml:"nginx_slow_start"`
	HaproxySocketAddr                     string `json:"-" toml:"haproxy_socket_addr"`
	HaproxyAddServerAttributesString      string `json:"-" toml:"haproxy_add_server_attributes_string"`
	HaproxyAddServerSSLAttributesString   string `json:"-" toml:"haproxy_add_server_ssl_attributes_string"`
	HaproxyAddServerGRPCAttributesString  string `json:"-" toml:"haproxy_add_server_grpc_attributes_string"`
	HaproxyServerNamePrefix               string `json:"-" toml:"haproxy_server_name_prefix"`
	HaproxyServerNameHostPortSeparator    string `json:"-" toml:"haproxy_server_name_host_port_delimiter"`
	HaproxyBackendNameSeparator           string `json:"-" toml:"haproxy_backend_name_separator"`
	HaproxyBackendIncludeRoutingTagSuffix bool   `json:"-" toml:"haproxy_backend_include_routing_tag_suffix"`
}

// DataManager manages namespaces and data for those namespaces
type DataManager struct {
	mu                             sync.RWMutex             // Mutex for concurrency control
	namespaces                     map[string]NamespaceData // Map of namespaces to NamespaceData
	LastKnownVhosts                Vhosts
	LastKnownBackends              map[string]bool
	LastKnownBackendProtocols      map[string]string `json:",omitempty"`
	LastReloadTimestamp            time.Time         // Timestamp of creation or modification
	LastUpstreamAPIUpdateTimestamp time.Time
	StaticData                     StaticConfig
}

// DataManagerSnapshot is a serializable copy of runtime metadata required to reconcile
// when the upstream controller is temporarily unreachable.
type DataManagerSnapshot struct {
	Namespaces                     map[string]NamespaceData `json:"namespaces"`
	LastKnownVhosts                Vhosts                   `json:"last_known_vhosts"`
	LastKnownBackends              map[string]bool          `json:"last_known_backends"`
	LastKnownBackendProtocols      map[string]string        `json:"last_known_backend_protocols,omitempty"`
	LastReloadTimestamp            time.Time                `json:"last_reload_timestamp"`
	LastUpstreamAPIUpdateTimestamp time.Time                `json:"last_upstream_api_update_timestamp"`
}

// NewDataManager creates a new instance of DataManager
func NewDataManager(inXproxy string, inProxyPlatform string, inLeftDelimiter string, inRightDelimiter string,
	inNginxMaxFailsUpstream int, inNginxFailTimeoutUpstream string, inNginxSlowStartUpstream string, inHaproxySocketAddr string, inHaproxyAddServerAttributesString string, inHaproxyAddServerSSLAttributesString string, inHaproxyAddServerGRPCAttributesString string,
	inHaproxyServerNamePrefix string, inHaproxyServerNameHostPortSeparator string, inHaproxyBackendNameSeparator string, inHaproxyBackendIncludeRoutingTagSuffix bool) *DataManager {
	emptyLastKnownVhosts := Vhosts{}
	emptyLastKnownVhosts.Vhosts = make(map[string]bool)
	return &DataManager{
		namespaces: make(map[string]NamespaceData),
		StaticData: StaticConfig{Xproxy: inXproxy, ProxyPlatform: inProxyPlatform, LeftDelimiter: inLeftDelimiter, RightDelimiter: inRightDelimiter,
			NginxMaxFailsUpstream: inNginxMaxFailsUpstream, NginxFailTimeoutUpstream: inNginxFailTimeoutUpstream, NginxSlowStartUpstream: inNginxSlowStartUpstream,
			HaproxySocketAddr: inHaproxySocketAddr, HaproxyAddServerAttributesString: inHaproxyAddServerAttributesString, HaproxyAddServerSSLAttributesString: inHaproxyAddServerSSLAttributesString, HaproxyAddServerGRPCAttributesString: inHaproxyAddServerGRPCAttributesString,
			HaproxyServerNamePrefix: inHaproxyServerNamePrefix, HaproxyServerNameHostPortSeparator: inHaproxyServerNameHostPortSeparator,
			HaproxyBackendNameSeparator: inHaproxyBackendNameSeparator, HaproxyBackendIncludeRoutingTagSuffix: inHaproxyBackendIncludeRoutingTagSuffix},
		LastKnownVhosts:                emptyLastKnownVhosts,
		LastKnownBackends:              make(map[string]bool),
		LastKnownBackendProtocols:      make(map[string]string),
		LastReloadTimestamp:            time.Time{},
		LastUpstreamAPIUpdateTimestamp: time.Time{},
	}
}

// Create inserts data into a namespace
func (dm *DataManager) CreateNamespace(namespace string, inDrove []string, inUser string, inPass string, inAccessToken string,
	inRealm string, inRealmSuffix string, inRoutingTag string, inLeaderVhost string) error {
	dm.mu.Lock()         // Lock to ensure concurrent writes are handled
	defer dm.mu.Unlock() // Ensure the lock is always released

	// Start the operation log
	logger.WithFields(logrus.Fields{
		"operation": "create",
		"namespace": namespace,
	}).Info("Attempting to create Namespace")

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		dm.namespaces[namespace] = NamespaceData{
			Drove: DroveConfig{
				Name:        namespace,
				Drove:       inDrove,
				User:        inUser,
				Pass:        inPass,
				AccessToken: inAccessToken,
				Realm:       inRealm,
				RealmSuffix: inRealmSuffix,
				RoutingTag:  inRoutingTag,
				LeaderVHost: inLeaderVhost,
			},
			Timestamp: time.Now(),
		}
	}

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": "create",
		"namespace": namespace,
	}).Info("Namespace created successfully")
	return nil
}

func (dm *DataManager) ReadDroveConfig(namespace string) (DroveConfig, error) {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadDroveConfig"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return DroveConfig{}, err
	}

	ns := dm.namespaces[namespace]

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
	}).Trace("ReadDroveConfig successfully")

	return ns.Drove, nil //returning copy
}

func (dm *DataManager) ReadLastTimestamp(namespace string) (time.Time, error) {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadLastTimestamps"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return time.Time{}, err
	}

	ns := dm.namespaces[namespace]

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
		"Timestamp": ns.Timestamp,
	}).Trace("ReadLastTimestamps successfully")

	return ns.Timestamp, nil //returning copy
}

func (dm *DataManager) ReadLeader(namespace string) (LeaderController, error) {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadLeader"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return LeaderController{}, err
	}

	ns := dm.namespaces[namespace]

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
		"leader":    ns.Leader,
	}).Trace("ReadLeader successfully")

	return ns.Leader, nil //returning copy
}

func (dm *DataManager) UpdateLeader(namespace string, leader LeaderController) error {
	dm.mu.Lock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.Unlock() // Ensure the lock is always released
	operation := "UpdateLeader"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return err
	}

	ns := dm.namespaces[namespace]
	ns.Leader = leader
	ns.Timestamp = time.Now() // Update timestamp on modification
	dm.namespaces[namespace] = ns

	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
		"leader":    ns.Leader,
		"time":      ns.Timestamp,
	}).Trace("UpdateLeader data finished successfully")
	return nil
}

func (dm *DataManager) ReadApps(namespace string) (map[string]App, error) {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadLeader"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return map[string]App{}, err
	}

	ns := dm.namespaces[namespace]

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
		"apps":      ns.Apps,
	}).Trace("ReadApp successfully")

	return cloneApps(ns.Apps), nil //returning copy
}

func (dm *DataManager) UpdateApps(namespace string, apps map[string]App) error {
	dm.mu.Lock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.Unlock() // Ensure the lock is always released
	operation := "UpdateApps"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return err
	}

	ns := dm.namespaces[namespace]
	ns.Apps = apps
	ns.Timestamp = time.Now() // Update timestamp on modification
	dm.namespaces[namespace] = ns

	logger.WithFields(logrus.Fields{
		"operation": operation,
		"namespace": namespace,
		"apps":      dm.namespaces[namespace].Apps,
		"time":      dm.namespaces[namespace].Timestamp,
	}).Trace("UpdateApps finished successfully")
	return nil
}

func (dm *DataManager) ReadKnownVhosts(namespace string) (Vhosts, error) {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadKnownVhosts"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return Vhosts{}, err
	}

	ns := dm.namespaces[namespace]

	// Log success
	logger.WithFields(logrus.Fields{
		"operation":   operation,
		"namespace":   namespace,
		"knownVHosts": ns.KnownVHosts,
	}).Trace("ReadKnownVhosts successfully")

	return cloneVhosts(ns.KnownVHosts), nil //returning copy
}

func (dm *DataManager) ReadAllKnownVhosts() Vhosts {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadAllKnownVhosts"

	allKnownVhosts := Vhosts{}
	allKnownVhosts.Vhosts = make(map[string]bool)

	for _, data := range dm.namespaces {
		for key, value := range data.KnownVHosts.Vhosts {
			allKnownVhosts.Vhosts[key] = value
		}
	}

	// Log success
	logger.WithFields(logrus.Fields{
		"operation": operation,
		"allApps":   allKnownVhosts,
	}).Trace("ReadAllKnownVhosts successfully")

	return allKnownVhosts //returning copy
}

func (dm *DataManager) UpdateKnownVhosts(namespace string, KnownVHosts Vhosts) error {
	dm.mu.Lock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.Unlock() // Ensure the lock is always released
	operation := "UpdateKnownVhosts"

	// Ensure namespace exists
	if _, exists := dm.namespaces[namespace]; !exists {
		logger.WithFields(logrus.Fields{
			"operation": operation,
			"namespace": namespace,
		}).Error("NamespaceData read failed")
		err := fmt.Errorf("namespace '%s' not found", namespace)
		return err
	}

	ns := dm.namespaces[namespace]
	ns.KnownVHosts = KnownVHosts
	ns.Timestamp = time.Now() // Update timestamp on modification
	dm.namespaces[namespace] = ns

	logger.WithFields(logrus.Fields{
		"operation":  operation,
		"namespace":  namespace,
		"knownHosts": dm.namespaces[namespace].KnownVHosts,
		"time":       dm.namespaces[namespace].Timestamp,
	}).Debug("UpdateKnownVhosts finished successfully")
	return nil
}

func (dm *DataManager) ReadLastReloadTimestamps() time.Time {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "LastReloadTimestamp"

	// Log success
	logger.WithFields(logrus.Fields{
		"operation":           operation,
		"LastReloadTimestamp": dm.LastReloadTimestamp,
	}).Trace("ReadLastReloadTimestamps successfully")

	return dm.LastReloadTimestamp //returning copy
}
func (dm *DataManager) UpdateReloadTimestamps(startTime time.Time) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	operation := "UpdateReloadTimestamp"

	dm.LastReloadTimestamp = startTime

	logger.WithFields(logrus.Fields{
		"operation":           operation,
		"LastReloadTimestamp": dm.LastReloadTimestamp,
	}).Trace("UpdateLastReloadTimestamps finished successfully")
	return nil
}

func (dm *DataManager) ReadLastUpstreamAPIUpdateTimestamps() time.Time {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "LastUpstreamAPIUpdateTimestamp"
	// Log success
	logger.WithFields(logrus.Fields{
		"operation":                      operation,
		"LastUpstreamAPIUpdateTimestamp": dm.LastUpstreamAPIUpdateTimestamp,
	}).Trace("ReadLastUpstreamAPIUpdateTimestamps successfully")

	return dm.LastUpstreamAPIUpdateTimestamp //returning copy
}

func (dm *DataManager) UpdateUpstreamAPIUpdateTimestamps(updateTime time.Time) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	operation := "UpdateUpstreamAPIUpdateTimestamp"

	dm.LastUpstreamAPIUpdateTimestamp = updateTime

	logger.WithFields(logrus.Fields{
		"operation":                      operation,
		"LastUpstreamAPIUpdateTimestamp": dm.LastUpstreamAPIUpdateTimestamp,
	}).Trace("UpdateLastUpstreamAPIUpdateTimestamps finished successfully")
	return nil
}

func (dm *DataManager) ReadLastKnownVhosts() Vhosts {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadLastKnownVhosts"

	// Log success
	logger.WithFields(logrus.Fields{
		"operation":       operation,
		"LastKnownVhosts": dm.LastKnownVhosts,
	}).Trace("LastKnownVhosts successfully")

	return cloneVhosts(dm.LastKnownVhosts) //returning copy
}

func (dm *DataManager) UpdateLastKnownVhosts(inLastKnownVhosts Vhosts) error {
	dm.mu.Lock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.Unlock() // Ensure the lock is always released
	operation := "UpdateLastKnownVhosts"

	dm.LastKnownVhosts = inLastKnownVhosts

	logger.WithFields(logrus.Fields{
		"operation":       operation,
		"LastKnownVhosts": dm.LastKnownVhosts,
	}).Debug("UpdateLastKnownVhosts finished successfully")
	return nil
}

func (dm *DataManager) ReadLastKnownBackends() map[string]bool {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	operation := "ReadLastKnownBackends"

	// Log success
	logger.WithFields(logrus.Fields{
		"operation":         operation,
		"LastKnownBackends": dm.LastKnownBackends,
	}).Trace("ReadLastKnownBackends successfully")

	return cloneBackends(dm.LastKnownBackends) //returning copy
}

func (dm *DataManager) UpdateLastKnownBackends(inLastKnownBackends map[string]bool) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	operation := "UpdateLastKnownBackends"

	dm.LastKnownBackends = inLastKnownBackends

	logger.WithFields(logrus.Fields{
		"operation":         operation,
		"LastKnownBackends": dm.LastKnownBackends,
	}).Trace("UpdateLastKnownBackends finished successfully")
	return nil
}

func (dm *DataManager) ReadLastKnownBackendProtocols() map[string]string {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	operation := "ReadLastKnownBackendProtocols"

	logger.WithFields(logrus.Fields{
		"operation":                 operation,
		"LastKnownBackendProtocols": dm.LastKnownBackendProtocols,
	}).Trace("ReadLastKnownBackendProtocols successfully")

	return cloneBackendProtocols(dm.LastKnownBackendProtocols)
}

func (dm *DataManager) UpdateLastKnownBackendProtocols(inLastKnownBackendProtocols map[string]string) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	operation := "UpdateLastKnownBackendProtocols"

	dm.LastKnownBackendProtocols = cloneBackendProtocols(inLastKnownBackendProtocols)

	logger.WithFields(logrus.Fields{
		"operation":                 operation,
		"LastKnownBackendProtocols": dm.LastKnownBackendProtocols,
	}).Trace("UpdateLastKnownBackendProtocols finished successfully")
	return nil
}

func (dm *DataManager) ReadAllNamespace() map[string]NamespaceData {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadAllNamespace"

	// Start the operation log
	logger.WithFields(logrus.Fields{
		"operation": operation,
	}).Trace("ReadAllNamespace data successfully")

	return cloneNamespaces(dm.namespaces) //returning copy
}

// Read retrieves data from a specific namespace
func (dm *DataManager) ReadStaticData() StaticConfig {
	dm.mu.RLock()         // Read lock to allow multiple concurrent reads
	defer dm.mu.RUnlock() // Ensure the lock is always released
	operation := "ReadStaticData"

	// Start the operation log
	logger.WithFields(logrus.Fields{
		"operation":  operation,
		"staticData": dm.StaticData,
	}).Trace("ReadStaticData successfully")

	return dm.StaticData //returning copy
}

func (dm *DataManager) ExportSnapshot() DataManagerSnapshot {
	dm.mu.RLock()
	defer dm.mu.RUnlock()

	return DataManagerSnapshot{
		Namespaces:                     cloneNamespaces(dm.namespaces),
		LastKnownVhosts:                cloneVhosts(dm.LastKnownVhosts),
		LastKnownBackends:              cloneBackends(dm.LastKnownBackends),
		LastKnownBackendProtocols:      cloneBackendProtocols(dm.LastKnownBackendProtocols),
		LastReloadTimestamp:            dm.LastReloadTimestamp,
		LastUpstreamAPIUpdateTimestamp: dm.LastUpstreamAPIUpdateTimestamp,
	}
}

// ImportSnapshot restores last-known runtime metadata for namespaces that still exist in current config.
// Drove namespace connection/auth details continue to come from nixy.toml.
func (dm *DataManager) ImportSnapshot(snapshot DataManagerSnapshot) int {
	return len(dm.ImportSnapshotForNamespaces(snapshot, nil))
}

// ImportSnapshotForNamespaces restores metadata only for selected namespaces.
// If namespaces is nil, all namespaces from the snapshot are considered.
func (dm *DataManager) ImportSnapshotForNamespaces(snapshot DataManagerSnapshot, namespaces map[string]bool) []string {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	restoredNames := make([]string, 0)
	for namespace, snapshotNamespace := range snapshot.Namespaces {
		if namespaces != nil && !namespaces[namespace] {
			continue
		}
		current, exists := dm.namespaces[namespace]
		if !exists {
			continue
		}

		current.Leader = snapshotNamespace.Leader
		current.Apps = cloneApps(snapshotNamespace.Apps)
		current.KnownVHosts = cloneVhosts(snapshotNamespace.KnownVHosts)
		if !snapshotNamespace.Timestamp.IsZero() {
			current.Timestamp = snapshotNamespace.Timestamp
		}
		dm.namespaces[namespace] = current
		restoredNames = append(restoredNames, namespace)
	}

	// Keep global metadata in sync only when importing all namespaces.
	if namespaces == nil {
		dm.LastKnownVhosts = cloneVhosts(snapshot.LastKnownVhosts)
		dm.LastKnownBackends = cloneBackends(snapshot.LastKnownBackends)
		dm.LastKnownBackendProtocols = cloneBackendProtocols(snapshot.LastKnownBackendProtocols)
		dm.LastReloadTimestamp = snapshot.LastReloadTimestamp
		dm.LastUpstreamAPIUpdateTimestamp = snapshot.LastUpstreamAPIUpdateTimestamp
	}

	sort.Strings(restoredNames)
	return restoredNames
}

func cloneBackends(backends map[string]bool) map[string]bool {
	return maps.Clone(backends)
}

func cloneBackendProtocols(protocols map[string]string) map[string]string {
	if protocols == nil {
		return make(map[string]string)
	}
	return maps.Clone(protocols)
}

func cloneVhosts(source Vhosts) Vhosts {
	cloned := source
	cloned.Vhosts = maps.Clone(source.Vhosts)
	return cloned
}

func cloneApps(apps map[string]App) map[string]App {
	cloned := maps.Clone(apps)
	for appID, app := range cloned {
		app.Hosts = slices.Clone(app.Hosts)
		app.Tags = maps.Clone(app.Tags)
		app.Groups = maps.Clone(app.Groups)
		for groupName, group := range app.Groups {
			group.Hosts = slices.Clone(group.Hosts)
			group.Tags = maps.Clone(group.Tags)
			app.Groups[groupName] = group
		}
		cloned[appID] = app
	}
	return cloned
}

func cloneNamespaces(namespaces map[string]NamespaceData) map[string]NamespaceData {
	cloned := maps.Clone(namespaces)
	for namespace, data := range cloned {
		data.Drove.Drove = slices.Clone(data.Drove.Drove)
		data.Apps = cloneApps(data.Apps)
		data.KnownVHosts = cloneVhosts(data.KnownVHosts)
		cloned[namespace] = data
	}
	return cloned
}
