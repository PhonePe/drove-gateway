package main

import (
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/google/renameio"
	"github.com/sirupsen/logrus"
)

type NamespaceRenderingData struct {
	LeaderVHost string
	Leader      LeaderController
	RoutingTag  string `json:"-"`
}

type RenderingData struct {
	Xproxy                                string
	ProxyPlatform                         string                            `json:"-"`
	LeftDelimiter                         string                            `json:"-" toml:"left_delimiter"`
	RightDelimiter                        string                            `json:"-" toml:"right_delimiter"`
	NginxMaxFailsUpstream                 int                               `json:"-" toml:"max_fails"`
	NginxFailTimeoutUpstream              string                            `json:"-" toml:"nginx_fail_timeout"`
	NginxSlowStartUpstream                string                            `json:"-" toml:"nginx_slow_start"`
	HaproxySocketAddr                     string                            `json:"-" toml:"haproxy_socket_addr"`
	HaproxyAddServerAttributesString      string                            `json:"-" toml:"haproxy_add_server_attributes_string"`
	HaproxyAddServerSSLAttributesString   string                            `json:"-" toml:"haproxy_add_server_ssl_attributes_string"`
	HaproxyAddServerGRPCAttributesString  string                            `json:"-" toml:"haproxy_add_server_grpc_attributes_string"`
	HaproxyServerNamePrefix               string                            `json:"-" toml:"haproxy_server_name_prefix"`
	HaproxyServerNameHostPortSeparator    string                            `json:"-" toml:"haproxy_server_name_host_port_delimiter"`
	HaproxyBackendNameSeparator           string                            `json:"-" toml:"haproxy_backend_name_separator"`
	HaproxyBackendIncludeRoutingTagSuffix bool                              `json:"-" toml:"haproxy_backend_include_routing_tag_suffix"`
	Namespaces                            map[string]NamespaceRenderingData `json:"namespaces"`
	Apps                                  map[string]App
	currentBackendNames                   map[string]bool   `json:"-"`
	currentBackendProtocols               map[string]string `json:"-"`
}

var tmplCache *template.Template
var tmplCacheErr error
var tmplCacheOnce sync.Once

func setLastSync(ts time.Time) {
	config.Lock()
	config.LastUpdates.LastSync = ts
	config.Unlock()
}

func setLastConfigValid(ts time.Time) {
	config.Lock()
	config.LastUpdates.LastConfigValid = ts
	config.Unlock()
}

func setLastProxyProgramReload(ts time.Time) {
	config.Lock()
	config.LastUpdates.LastProxyProgramReload = ts
	config.Unlock()
}

func setLastConfigRendered(ts time.Time) {
	config.Lock()
	config.LastUpdates.LastConfigRendered = ts
	config.Unlock()
}

func reload() error {
	start := time.Now()
	var err error
	data := RenderingData{}
	createRenderingData(&data)
	setLastSync(time.Now())

	if !GlobalProxyManager.IsRuntimeAPIUpstreamUpdateEnabled() {
		logger.Debug("Runtime API calls to update upstreams are disabled")

		GlobalProxyManager.UpdateAPIUpdatesHealthStatus(true, "OK: Not in use, full reloads are enabled")

		// Any use of runtime API is disabled, so we must perform a full reload.
		// We still need to calculate backend names to update the database.
		err = updateAndReloadConfig(&data)
		_ = db.UpdateReloadTimestamps(start)
		if err != nil {
			logger.WithFields(logrus.Fields{
				"error": err.Error(),
			}).Error("unable to reload " + data.ProxyPlatform + " config")
			go Metrics.CountFailedReloads.Inc()
			return err
		}
	} else {
		logger.Debug("Runtime API calls to update upstreams are enabled")
		//Use of runtime API is enabled
		//For HAProxy, if config reload is disabled, only use API to update backends. it is responsibility fo config to maintain state across restarts e.g. with global-server-state-file. TO-DO: possible to update config only
		//For Nginx+, ngx http_api maintains it's own state files if referenced in the running nginx config. Hence no templating is done at all when reload is disabled
		if ConfigReloadDisabled {
			logger.Warn(data.ProxyPlatform + ":  reload has been disabled")
		} else {
			vhosts := db.ReadAllKnownVhosts()
			lastKnownVhosts := db.ReadLastKnownVhosts()

			// Generate a set of current backend names and server protocols to detect changes.
			currentBackendNames := data.currentBackendNames
			lastKnownBackendNames := db.ReadLastKnownBackends()
			protocolChanged := data.ProxyPlatform == "haproxy" &&
				!maps.Equal(data.currentBackendProtocols, db.ReadLastKnownBackendProtocols())

			// A reload is needed if vhosts have changed, if the set of backend names has changed
			// (implying a new routingTagValue), or if a backend's server_protocol tag has changed
			// (HAProxy runtime API cannot mutate server proto/alpn in place).
			if !reflect.DeepEqual(vhosts, lastKnownVhosts) || !reflect.DeepEqual(currentBackendNames, lastKnownBackendNames) || protocolChanged {
				if !reflect.DeepEqual(vhosts, lastKnownVhosts) {
					logger.Info("Vhost changes detected. Need to reload config")
				} else if !reflect.DeepEqual(currentBackendNames, lastKnownBackendNames) {
					logger.Info("Routing tag changes detected, resulting in new backend names. Need to reload config")
				} else {
					logger.Info("Backend server_protocol tag changes detected. Need to reload config")
				}

				err = updateAndReloadConfig(&data)
				_ = db.UpdateReloadTimestamps(start)
				if err != nil {
					logger.WithFields(logrus.Fields{
						"error": err.Error(),
					}).Error("unable to update and reload " + data.ProxyPlatform + " config. Runtime api calls to update upstreams will be skipped.")
					return err
				}
			} else {
				logger.Debug("No changes detected in vhosts or backend names. No config update is necessary. Upstream updates will happen via " + config.ProxyPlatform + " apis")
			}
		}
		logger.Debug("Updating upstreams via " + data.ProxyPlatform + " api")
		if GlobalProxyManager != nil {
			err = GlobalProxyManager.Reconcile(&data)
			_ = db.UpdateUpstreamAPIUpdateTimestamps(start)
			if err != nil {
				logger.WithFields(logrus.Fields{
					"error": err.Error(),
				}).Error("unable to update upstreams via proxy manager api")
				GlobalProxyManager.UpdateAPIUpdatesHealthStatus(false, err.Error())
				logger.WithFields(logrus.Fields{
					"error": err.Error(),
				}).Error("unable to update upstreams via " + data.ProxyPlatform + " api")
				go Metrics.CountFailedReloads.Inc()
			} else {
				GlobalProxyManager.UpdateAPIUpdatesHealthStatus(true, "OK")
			}
		}
	}
	elapsed := time.Since(start)
	if err != nil {
		logger.WithFields(logrus.Fields{
			"error": err.Error(),
		}).Error("unable to complete reload/reconciliation")
		go Metrics.CountFailedReloads.Inc()
		return err
	}
	logger.WithFields(logrus.Fields{
		"took": elapsed,
	}).Debug("reload worker completed")

	return nil

}

func updateProxyConfig(data *RenderingData) error {
	logger.Debug("Updating " + data.ProxyPlatform + " config")
	setLastSync(time.Now())
	err := writeConf(data)
	if err != nil {
		logger.WithFields(logrus.Fields{
			"error": err.Error(),
		}).Error("unable to write " + data.ProxyPlatform + " config")
		go Metrics.CountFailedReloads.Inc()
		return err
	}
	setLastConfigValid(time.Now())
	return nil
}

func updateAndReloadConfig(data *RenderingData) error {
	logger.Debug("Updating config with reload")
	start := time.Now()
	vhosts := db.ReadAllKnownVhosts()
	err := updateProxyConfig(data)
	if err != nil {
		return err
	}

	err = GlobalProxyManager.Reload()

	if err != nil {
		logger.WithFields(logrus.Fields{
			"error": err.Error(),
		}).Error("unable to reload " + data.ProxyPlatform)
		go Metrics.CountFailedReloads.Inc()
	} else {
		elapsed := time.Since(start)
		go Metrics.CountSuccessfulReloads.Inc()
		go func() {
			Metrics.HistogramReloadDuration.Observe(float64(elapsed) / float64(time.Second))
		}()
		setLastProxyProgramReload(time.Now())
		if err := db.UpdateLastKnownVhosts(vhosts); err != nil {
			logger.WithError(err).Warn("Failed to persist last known vhosts after successful reload")
		}
		if err := db.UpdateLastKnownBackends(data.currentBackendNames); err != nil {
			logger.WithError(err).Warn("Failed to persist last known backends after successful reload")
		}
		if data.ProxyPlatform == "haproxy" {
			if err := db.UpdateLastKnownBackendProtocols(data.currentBackendProtocols); err != nil {
				logger.WithError(err).Warn("Failed to persist last known backend protocols after successful reload")
			}
		}
		//sleep some time for the reload to stabilize
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

func createRenderingData(data *RenderingData) {
	namespaceData := db.ReadAllNamespace()
	staticData := db.ReadStaticData()

	data.Xproxy = staticData.Xproxy
	data.ProxyPlatform = config.ProxyPlatform
	data.LeftDelimiter = staticData.LeftDelimiter
	data.RightDelimiter = staticData.RightDelimiter
	data.NginxFailTimeoutUpstream = staticData.NginxFailTimeoutUpstream
	data.NginxMaxFailsUpstream = staticData.NginxMaxFailsUpstream
	data.NginxSlowStartUpstream = staticData.NginxSlowStartUpstream
	data.HaproxySocketAddr = staticData.HaproxySocketAddr
	data.HaproxyAddServerAttributesString = staticData.HaproxyAddServerAttributesString
	data.HaproxyAddServerSSLAttributesString = staticData.HaproxyAddServerSSLAttributesString
	data.HaproxyAddServerGRPCAttributesString = staticData.HaproxyAddServerGRPCAttributesString
	data.HaproxyServerNamePrefix = staticData.HaproxyServerNamePrefix
	data.HaproxyServerNameHostPortSeparator = staticData.HaproxyServerNameHostPortSeparator
	data.HaproxyBackendNameSeparator = staticData.HaproxyBackendNameSeparator
	data.HaproxyBackendIncludeRoutingTagSuffix = staticData.HaproxyBackendIncludeRoutingTagSuffix
	data.Namespaces = make(map[string]NamespaceRenderingData)
	data.currentBackendNames = make(map[string]bool)
	if data.ProxyPlatform == "haproxy" {
		data.currentBackendProtocols = make(map[string]string)
	}

	allApps := make(map[string]App)

	for name, nmData := range namespaceData {
		data.Namespaces[name] = NamespaceRenderingData{
			LeaderVHost: nmData.Drove.LeaderVHost,
			Leader:      nmData.Leader,
			RoutingTag:  nmData.Drove.RoutingTag,
		}

		//Merging App if already exists
		for appId, appData := range nmData.Apps {
			appData.RoutingTagKey = nmData.Drove.RoutingTag
			if existingAppData, ok := allApps[appId]; ok {
				//Appending hosts
				existingAppData.Hosts = append(existingAppData.Hosts, appData.Hosts...)

				//adding same as that of app refresh logic in drove client
				if existingAppData.Tags == nil {
					existingAppData.Tags = make(map[string]string)
				}
				if appData.Tags != nil {
					for tagK, tagV := range appData.Tags {
						existingAppData.Tags[tagK] = tagV
					}
				}

				if existingAppData.Groups == nil {
					existingAppData.Groups = make(map[string]HostGroup)
				}

				if appData.Groups != nil {
					for groupName, groupData := range appData.Groups {
						if existingGroup, ok := existingAppData.Groups[groupName]; ok {

							//Appending hosts
							existingGroup.Hosts = append(existingGroup.Hosts, groupData.Hosts...)

							if existingGroup.Tags == nil {
								existingGroup.Tags = make(map[string]string)
							}

							if groupData.Tags != nil {
								for tn, tv := range groupData.Tags {
									existingGroup.Tags[tn] = tv
								}
							}
							existingAppData.Groups[groupName] = existingGroup
						} else {
							existingAppData.Groups[groupName] = groupData
						}
					}
				}
				allApps[appId] = existingAppData
			} else {
				allApps[appId] = appData
			}
		}
	}

	data.Apps = allApps

	for _, app := range data.Apps {
		if app.Vhost != "" {
			for groupName, groupData := range app.Groups {
				logrus.Debug("Group: " + groupName + " Data: " + fmt.Sprintf("%+v", groupData))
				backendName := GlobalProxyManager.GenerateStableBackendName(app, groupName)
				if backendName == "" {
					continue
				}
				data.currentBackendNames[backendName] = true
				if data.ProxyPlatform != "haproxy" {
					continue
				}
				// In runtime-only mode distinguish an existing untagged group from a new group.
				protocol := resolveServerProtocolTag(app.Tags, groupData.Tags)
				if protocol != "" || ConfigReloadDisabled {
					// Multiple routing groups can share a backend.
					data.currentBackendProtocols[backendName+"/"+groupName] = protocol
				}
			}
		}
	}

	logger.WithFields(logrus.Fields{
		"data": data,
	}).Trace("Rendering data generated")
}

func renderConfigFromTemplate(tmpl *template.Template, data *RenderingData, file *os.File) error {
	start := time.Now()
	err := tmpl.Execute(file, data)
	duration := time.Since(start)
	resultLabel := "success"
	if err != nil {
		resultLabel = "error"
	}
	Metrics.TemplateRenderDuration.WithLabelValues(resultLabel).Observe(float64(duration) / float64(time.Second))
	return err
}

func writeConf(data *RenderingData) error {
	template, err := getTmpl(templatePath)
	if err != nil {
		return err
	}

	parent := filepath.Dir(ConfigPath)
	tmpFile, err := os.CreateTemp(parent, GlobalProxyManager.GetTempFilePattern())
	if err != nil {
		return err
	}
	tmpFileClosed := false
	defer func() {
		if tmpFileClosed {
			return
		}
		err = tmpFile.Close()
		if err != nil {
			logger.WithFields(logrus.Fields{
				"file":  tmpFile.Name(),
				"error": err,
			}).Warning("Failed to close temporary file")
		}
	}()
	defer func() {
		err = os.Remove(tmpFile.Name())
		if err != nil {
			logger.WithFields(logrus.Fields{
				"file":  tmpFile.Name(),
				"error": err,
			}).Warning("Failed to remove temporary file")
		}
	}()

	err = renderConfigFromTemplate(template, data, tmpFile)
	if err != nil {
		updateHealthStatus(&health.Config, Metrics.GaugeConfigGenerationHealthy, false, err.Error())
		return err
	}
	setLastConfigRendered(time.Now())
	err = GlobalProxyManager.CheckConfig(tmpFile.Name())
	if err != nil {
		updateHealthStatus(&health.Config, Metrics.GaugeConfigGenerationHealthy, false, err.Error())
		logger.Error("Error in config generated")
	} else {
		updateHealthStatus(&health.Config, Metrics.GaugeConfigGenerationHealthy, true, "OK")
	}
	if err != nil {
		return err
	}

	logger.WithFields(logrus.Fields{
		"file": ConfigPath,
	}).Info("Writing new config")
	if err := tmpFile.Close(); err != nil {
		return err
	}
	tmpFileClosed = true
	newConfigContent, err := os.ReadFile(tmpFile.Name())
	if err != nil {
		return err
	}
	fileMode := os.FileMode(0o644)
	if info, statErr := os.Stat(ConfigPath); statErr == nil {
		fileMode = info.Mode().Perm()
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	err = renameio.WriteFile(ConfigPath, newConfigContent, fileMode)
	if err != nil {
		return err
	}
	return nil
}

func IsUnixSocketAddr(addr string) bool {
	if strings.HasPrefix(addr, "ipv4@") || strings.HasPrefix(addr, "ipv6@") {
		return false
	}
	if strings.Contains(addr, ":") {
		return false
	}
	return true
}

func isHTTPHostGroup(hosts []Host) bool {
	for _, host := range hosts {
		if host.PortType != "http" && host.PortType != "https" {
			return false
		}
	}
	return true
}

func resolveWithIPFallback(hostname string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(config.DnsResolutionTimeoutSec)*time.Second)
	defer cancel()
	ip, err := resolveHostnameToIP(ctx, hostname)
	if err != nil {
		logger.WithFields(logrus.Fields{
			"hostname": hostname,
			"error":    err,
		}).Warning("DNS resolution failed, falling back to hostname")
		updateHealthStatus(&health.ResolverHealth, Metrics.GaugeResolverHealthy, false, fmt.Sprintf("DNS resolution failed for %s: %v", hostname, err))
		return hostname, err
	}
	updateHealthStatus(&health.ResolverHealth, Metrics.GaugeResolverHealthy, true, "OK")
	return ip, nil
}

func resolveHostnameToIP(ctx context.Context, hostname string) (string, error) {
	resolver := net.Resolver{}
	ips, err := resolver.LookupHost(ctx, hostname)
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("no IP addresses found for hostname: %s", hostname)
	}
	return ips[0], nil
}

func getTmpl(proxyTemplatePath string) (*template.Template, error) {
	tmplCacheOnce.Do(func() {
		logger.WithFields(logrus.Fields{
			"file": proxyTemplatePath,
		}).Info("Reading template")
		tmplCache, tmplCacheErr = template.New(filepath.Base(proxyTemplatePath)).
			Delims(config.LeftDelimiter, config.RightDelimiter).
			Funcs(template.FuncMap{
				"hasPrefix": strings.HasPrefix,
				"hasSuffix": strings.HasSuffix,
				"contains":  strings.Contains,
				"split":     strings.Split,
				"join":      strings.Join,
				"trim":      strings.Trim,
				"replace":   strings.Replace,
				"tolower":   strings.ToLower,
				"getenv":    os.Getenv,
				"datetime":  time.Now,
				"hostport": func(host string, port any) string {
					return net.JoinHostPort(host, fmt.Sprint(port))
				},
				"serverprotocol": resolveServerProtocolTag,
			}).
			ParseFiles(proxyTemplatePath)
		if tmplCacheErr != nil {
			logger.WithFields(logrus.Fields{
				"error": tmplCacheErr,
				"file":  proxyTemplatePath,
			}).Error("unable to read template")
			updateHealthStatus(&health.Template, Metrics.GaugeTemplateRenderingHealthy, false, tmplCacheErr.Error())
		} else {
			logger.WithFields(logrus.Fields{
				"file": proxyTemplatePath,
			}).Info("Template read successfully")
			updateHealthStatus(&health.Template, Metrics.GaugeTemplateRenderingHealthy, true, "OK")
		}
	})
	return tmplCache, tmplCacheErr
}

type reconcileLoop struct {
	pendingReconcile  bool
	unresponsiveSince time.Time
	thresholdBreached bool
}

func reloadWorker() {
	go func() {
		// A ticker channel to limit reloads, 1s is enough for now.
		// Keep at most one pending reconcile trigger locally so we do not drain the queue while
		// proxy restart is in progress.
		ticker := time.NewTicker(1 * time.Second)
		loop := reconcileLoop{}
		for range ticker.C {
			// If proxy restart is in progress, wait until proxy control-plane is reachable before
			// consuming queued reconcile events. This avoids losing events to failed reconciles.
			if proxyRestartInProgress.Load() {
				if GlobalProxyManager == nil || !GlobalProxyManager.IsControlPlaneResponsive() {
					if loop.unresponsiveSince.IsZero() {
						loop.unresponsiveSince = time.Now()
					}
					unresponsiveFor := time.Since(loop.unresponsiveSince)
					timeout := time.Duration(config.ProxyControlPlaneTimeoutSec) * time.Second
					if unresponsiveFor > timeout {
						msg := fmt.Sprintf("proxy control-plane unresponsive for %s (timeout=%s)", unresponsiveFor.Truncate(time.Second), timeout)
						updateHealthStatus(&health.ProxyControlPlane, Metrics.GaugeProxyControlPlaneHealthy, false, msg)
						if !loop.thresholdBreached {
							Metrics.CountProxyControlPlaneTimeouts.Inc()
							logger.WithField("timeout", timeout).Error("Proxy control-plane unresponsive beyond configured timeout")
							loop.thresholdBreached = true
						}
					}
					logger.Debug("Proxy restart in progress and control-plane not responsive yet; deferring reconciliation")
					continue
				}
				proxyRestartInProgress.Store(false)
				loop.unresponsiveSince = time.Time{}
				loop.thresholdBreached = false
				updateHealthStatus(&health.ProxyControlPlane, Metrics.GaugeProxyControlPlaneHealthy, true, "OK")
				logger.Info("Proxy control-plane is responsive again; resuming reconciliation processing")
			}

			if !loop.pendingReconcile {
				select {
				case <-appsConfigUpdateSignalQueue:
					loop.pendingReconcile = true
				default:
					continue
				}
			}

			// SIGUSR1 may arrive between the earlier readiness check and this point.
			// Preserve the pending reconcile and retry once the proxy is responsive again.
			if proxyRestartInProgress.Load() {
				continue
			}

			if err := reload(); err != nil {
				logger.WithField("error", err).Warn("Reconciliation failed; retaining pending trigger for retry")
				continue
			}
			loop.pendingReconcile = false
		}
	}()
}
