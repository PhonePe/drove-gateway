package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"text/template"

	runtime_models "github.com/haproxytech/client-native/v5/models"
	runtime_api "github.com/haproxytech/client-native/v5/runtime"
)

type recordedAddServerCall struct {
	backend    string
	serverName string
	params     string
}

type fakeHaproxyRuntimeClient struct {
	runtime_api.Runtime
	mu             sync.Mutex
	rawResponse    []string
	serversByBe    map[string][]*runtime_models.RuntimeServer
	addServerCalls []recordedAddServerCall
	setStateCalls  []string
}

func (f *fakeHaproxyRuntimeClient) ExecuteRaw(command string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if command == "show servers state" {
		return f.rawResponse, nil
	}
	return nil, nil
}

func (f *fakeHaproxyRuntimeClient) GetServersState(backend string) (runtime_models.RuntimeServers, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.serversByBe[backend], nil
}

func (f *fakeHaproxyRuntimeClient) AddServer(backend, name, attributes string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addServerCalls = append(f.addServerCalls, recordedAddServerCall{
		backend:    backend,
		serverName: name,
		params:     attributes,
	})
	return nil
}

func (f *fakeHaproxyRuntimeClient) SetServerState(backend, server, state string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setStateCalls = append(f.setStateCalls, backend+"/"+server+"="+state)
	return nil
}

var initMetricsOnce sync.Once

func initTestGlobals() {
	config = Config{
		LeftDelimiter:                         "{{",
		RightDelimiter:                        "}}",
		ProxyPlatform:                         "haproxy",
		DnsResolutionTimeoutSec:               2,
		HaproxyServerNamePrefix:               "server",
		HaproxyServerNameHostPortSeparator:    "_",
		HaproxyBackendNameSeparator:           "_",
		HaproxyBackendIncludeRoutingTagSuffix: false,
		HaproxyAddServerAttributesString:      "on-marked-down shutdown-sessions",
		HaproxyAddServerSSLAttributesString:   "ssl verify none",
		HaproxyAddServerGRPCAttributesString:  "proto h2",
	}
	initMetricsOnce.Do(func() {
		setupPrometheusMetrics()
	})
	newHealth()
	GlobalProxyManager = &HAProxyManager{config: &config}
}

func TestResolveServerProtocolTag(t *testing.T) {
	tests := []struct {
		name      string
		appTags   map[string]string
		groupTags map[string]string
		want      string
	}{
		{
			name: "nil maps",
			want: "",
		},
		{
			name:    "app tag grpc",
			appTags: map[string]string{"server_protocol": "grpc"},
			want:    "grpc",
		},
		{
			name:      "group tag takes precedence and normalizes case",
			appTags:   map[string]string{"server_protocol": "http"},
			groupTags: map[string]string{"server_protocol": "  GRPC "},
			want:      "grpc",
		},
		{
			name:      "falls back to app tag when group tag empty",
			appTags:   map[string]string{"server_protocol": "grpc"},
			groupTags: map[string]string{"server_protocol": "   "},
			want:      "grpc",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveServerProtocolTag(tc.appTags, tc.groupTags)
			if got != tc.want {
				t.Fatalf("resolveServerProtocolTag(%v, %v) = %q, want %q", tc.appTags, tc.groupTags, got, tc.want)
			}
		})
	}
}

func TestBuildAddServerAttributes(t *testing.T) {
	mgr := &HaproxyManager{
		add_server_attributes_string:      "on-marked-down shutdown-sessions",
		add_server_ssl_attributes_string:  "ssl verify none",
		add_server_grpc_attributes_string: "proto h2",
	}

	tests := []struct {
		name           string
		portType       string
		serverProtocol string
		want           string
	}{
		{
			name:     "http without server_protocol",
			portType: "http",
			want:     "on-marked-down shutdown-sessions",
		},
		{
			name:     "https without server_protocol",
			portType: "https",
			want:     "on-marked-down shutdown-sessions ssl verify none",
		},
		{
			name:           "http with grpc (h2c, no ssl)",
			portType:       "http",
			serverProtocol: "grpc",
			want:           "on-marked-down shutdown-sessions proto h2",
		},
		{
			name:           "https with grpc (h2 with ssl)",
			portType:       "https",
			serverProtocol: "grpc",
			want:           "on-marked-down shutdown-sessions ssl verify none proto h2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mgr.buildAddServerAttributes(tc.portType, tc.serverProtocol)
			if got != tc.want {
				t.Fatalf("buildAddServerAttributes(%q, %q) = %q, want %q", tc.portType, tc.serverProtocol, got, tc.want)
			}
		})
	}

	emptyBaseMgr := &HaproxyManager{
		add_server_attributes_string:      "",
		add_server_ssl_attributes_string:  "ssl verify none",
		add_server_grpc_attributes_string: "proto h2",
	}
	if got := formatAddServerParams("10.0.0.1:50051", emptyBaseMgr.buildAddServerAttributes("http", "grpc")); got != "10.0.0.1:50051 proto h2" {
		t.Fatalf("unexpected params with empty base attrs: %q", got)
	}
	if got := formatAddServerParams("10.0.0.1:8080", emptyBaseMgr.buildAddServerAttributes("http", "")); got != "10.0.0.1:8080" {
		t.Fatalf("unexpected params with no attrs: %q", got)
	}
}

func TestReconcileAllBackendsRespectsServerProtocolTagOnRollingUpgrade(t *testing.T) {
	initTestGlobals()

	vhost := "opthub-jvm-gateway.drove.clm.phonepe.mi1"
	tlsVhost := "secure-grpc.drove.clm.phonepe.mi1"
	httpVhost := "plain-http.drove.clm.phonepe.mi1"

	// Existing server in HAProxy for vhost before rolling upgrade adds a second instance.
	fakeClient := &fakeHaproxyRuntimeClient{
		rawResponse: []string{
			"1",
			"# be_id be_name srv_id srv_name srv_addr srv_op_state srv_admin_state srv_uweight srv_iweight srv_time_since_last_change srv_check_status srv_check_result srv_check_health srv_check_state srv_agent_state bk_f_forced_id srv_f_forced_id srv_fqdn srv_port srvrecord srv_use_ssl srv_check_port srv_check_addr srv_agent_addr srv_agent_port",
			"5 " + vhost + " 1 server_127.0.0.1_50051 127.0.0.1 2 0 1 1 31 1 0 2 0 0 0 0 127.0.0.1 50051 - 0 0 - - 0",
		},
	}

	mgr := &HaproxyManager{
		client:                            fakeClient,
		add_server_attributes_string:      "on-marked-down shutdown-sessions",
		add_server_ssl_attributes_string:  "ssl verify none",
		add_server_grpc_attributes_string: "proto h2",
	}

	data := &RenderingData{
		Apps: map[string]App{
			vhost: {
				ID:    vhost,
				Vhost: vhost,
				Tags:  map[string]string{"server_protocol": "http"}, // Group overrides the app.
				Groups: map[string]HostGroup{
					vhost: {
						Tags: map[string]string{"server_protocol": "grpc"},
						Hosts: []Host{
							{Host: "127.0.0.1", Port: 50051, PortType: "http"},
							{Host: "127.0.0.2", Port: 50051, PortType: "http"}, // newly added during rolling upgrade
						},
					},
				},
			},
			tlsVhost: {
				ID:    tlsVhost,
				Vhost: tlsVhost,
				Tags:  map[string]string{"server_protocol": "grpc"},
				Groups: map[string]HostGroup{
					tlsVhost: {
						// No group protocol: inherit gRPC from the app.
						Hosts: []Host{
							{Host: "127.0.0.3", Port: 50051, PortType: "https"},
						},
					},
				},
			},
			httpVhost: {
				ID:    httpVhost,
				Vhost: httpVhost,
				Groups: map[string]HostGroup{
					httpVhost: {
						Hosts: []Host{
							{Host: "127.0.0.4", Port: 8080, PortType: "http"},
						},
					},
				},
			},
		},
	}

	if err := mgr.ReconcileAllBackends(data, false); err != nil {
		t.Fatalf("ReconcileAllBackends failed: %v", err)
	}

	gotByKey := make(map[string]string)
	for _, call := range fakeClient.addServerCalls {
		gotByKey[call.backend+"/"+call.serverName] = call.params
	}

	want := map[string]string{
		vhost + "/server_127.0.0.2_50051":    "127.0.0.2:50051 on-marked-down shutdown-sessions proto h2",
		tlsVhost + "/server_127.0.0.3_50051": "127.0.0.3:50051 on-marked-down shutdown-sessions ssl verify none proto h2",
		httpVhost + "/server_127.0.0.4_8080": "127.0.0.4:8080 on-marked-down shutdown-sessions",
	}

	if len(gotByKey) != len(want) {
		t.Fatalf("got %d AddServer calls (%v), want %d (%v)", len(gotByKey), gotByKey, len(want), want)
	}
	for k, wantParams := range want {
		if gotParams, ok := gotByKey[k]; !ok || gotParams != wantParams {
			t.Fatalf("AddServer[%s] = %q, want %q", k, gotParams, wantParams)
		}
	}
}

func TestSyncAppsAndVhostsMergesGroupTagsAcrossRollingUpgrade(t *testing.T) {
	initTestGlobals()

	db = *NewDataManager("test", "haproxy", "{{", "}}", 0, "1s", "0s", "/tmp/haproxy.sock",
		"on-marked-down shutdown-sessions", "ssl verify none", "proto h2", "server", "_", "_", false)
	if err := db.CreateNamespace("default", []string{"http://localhost:10000"}, "", "", "", "", "", "", ""); err != nil {
		t.Fatalf("CreateNamespace failed: %v", err)
	}

	droveCfg, err := db.ReadDroveConfig("default")
	if err != nil {
		t.Fatalf("ReadDroveConfig failed: %v", err)
	}

	vhost := "opthub-jvm-gateway.drove.clm.phonepe.mi1"
	jsonapps := &DroveApps{
		Status: "SUCCESS",
		Apps: []struct {
			ID      string            `json:"appId"`
			Vhost   string            `json:"vhost"`
			Tags    map[string]string `json:"tags"`
			AppName string            `json:"appName"`
			Hosts   []struct {
				Host     string `json:"host"`
				Port     int32  `json:"port"`
				PortType string `json:"portType"`
			} `json:"hosts"`
		}{
			{
				ID:      "opthub-v1",
				Vhost:   vhost,
				AppName: "opthub-jvm-gateway",
				Tags:    map[string]string{"env": "prod"},
				Hosts: []struct {
					Host     string `json:"host"`
					Port     int32  `json:"port"`
					PortType string `json:"portType"`
				}{
					{Host: "127.0.0.1", Port: 50051, PortType: "HTTP"},
				},
			},
			{
				ID:      "opthub-v2",
				Vhost:   vhost,
				AppName: "opthub-jvm-gateway",
				Tags:    map[string]string{"server_protocol": "grpc"},
				Hosts: []struct {
					Host     string `json:"host"`
					Port     int32  `json:"port"`
					PortType string `json:"portType"`
				}{
					{Host: "127.0.0.2", Port: 50051, PortType: "HTTP"},
				},
			},
		},
	}

	vhosts := Vhosts{Vhosts: map[string]bool{}}
	syncAppsAndVhosts(droveCfg, jsonapps, &vhosts)

	apps, err := db.ReadApps("default")
	if err != nil {
		t.Fatalf("ReadApps failed: %v", err)
	}
	app := apps[vhost]
	if app.Tags["server_protocol"] != "grpc" {
		t.Fatalf("expected app.Tags[server_protocol] == grpc, got %v", app.Tags)
	}
	if app.Groups[vhost].Tags["server_protocol"] != "grpc" {
		t.Fatalf("expected group.Tags[server_protocol] == grpc, got %v", app.Groups[vhost].Tags)
	}
	if app.Groups[vhost].Tags["env"] != "prod" {
		t.Fatalf("expected group.Tags[env] == prod, got %v", app.Groups[vhost].Tags)
	}

	// Verify createRenderingData populates currentBackendProtocols and snapshot round-trips it.
	var data RenderingData
	createRenderingData(&data)
	// Without a routing tag the vhost is also the group name.
	wantProtocols := map[string]string{vhost + "/" + vhost: "grpc"}
	if !maps.Equal(data.currentBackendProtocols, wantProtocols) {
		t.Fatalf("got protocols %v, want %v", data.currentBackendProtocols, wantProtocols)
	}
	if err := db.UpdateLastKnownBackendProtocols(data.currentBackendProtocols); err != nil {
		t.Fatalf("UpdateLastKnownBackendProtocols failed: %v", err)
	}
	snap := db.ExportSnapshot()
	if !maps.Equal(snap.LastKnownBackendProtocols, wantProtocols) {
		t.Fatalf("unexpected snapshot LastKnownBackendProtocols: %v", snap.LastKnownBackendProtocols)
	}
	// Verify NGINX backward compatibility: Host.PortType stays "http" and isHTTPHostGroup remains true.
	if !isHTTPHostGroup(app.Hosts) {
		t.Fatalf("expected isHTTPHostGroup to remain true for HTTP hosts with server_protocol tag")
	}

	jsonapps.Apps[0].Tags["server_protocol"] = "http"
	for _, lastProtocol := range []string{"grpc", "http"} {
		syncAppsAndVhosts(droveCfg, jsonapps, &vhosts)
		apps, err := db.ReadApps("default")
		if err != nil {
			t.Fatal(err)
		}
		app := apps[vhost]
		want := map[string]string{"server_protocol": lastProtocol, "env": "prod"}
		if !maps.Equal(app.Tags, want) || !maps.Equal(app.Groups[vhost].Tags, want) {
			t.Fatalf("expected last value to win: app=%v group=%v want=%v", app.Tags, app.Groups[vhost].Tags, want)
		}
		jsonapps.Apps[0], jsonapps.Apps[1] = jsonapps.Apps[1], jsonapps.Apps[0]
	}
}

func TestBackendProtocolsTrackRoutingGroupsIndependently(t *testing.T) {
	initTestGlobals()
	config.DroveNamespaces = []DroveNamespace{{Name: "default", RoutingTag: "env"}}
	setupDataManager()

	blue := HostGroup{Tags: map[string]string{"server_protocol": "grpc"}}
	green := HostGroup{Tags: map[string]string{"server_protocol": "http"}}
	render := func(groups map[string]HostGroup) map[string]string {
		t.Helper()
		app := App{Vhost: "payments", Groups: groups}
		if err := db.UpdateApps("default", map[string]App{app.Vhost: app}); err != nil {
			t.Fatal(err)
		}
		var data RenderingData
		createRenderingData(&data)
		return data.currentBackendProtocols
	}

	groups := map[string]HostGroup{"blue": blue, "green": green}
	want := map[string]string{"payments/blue": "grpc", "payments/green": "http"}
	for _, input := range []map[string]HostGroup{groups, {"green": green, "blue": blue}} {
		if got := render(input); !maps.Equal(got, want) {
			t.Fatalf("shared backend: got %v, want %v", got, want)
		}
	}

	blue.Tags["server_protocol"] = "http"
	want["payments/blue"] = "http"
	if got := render(groups); !maps.Equal(got, want) {
		t.Fatalf("protocol change: got %v, want %v", got, want)
	}
	delete(blue.Tags, "server_protocol")
	delete(want, "payments/blue")
	if got := render(groups); !maps.Equal(got, want) {
		t.Fatalf("protocol removal: got %v, want %v", got, want)
	}

	config.HaproxyBackendIncludeRoutingTagSuffix = true
	blue.Tags["server_protocol"] = "grpc"
	want = map[string]string{"payments_blue/blue": "grpc", "payments_green/green": "http"}
	if got := render(groups); !maps.Equal(got, want) {
		t.Fatalf("separate backends: got %v, want %v", got, want)
	}
}

func resetTestTemplateCache() {
	tmplCacheOnce = sync.Once{}
	tmplCache, tmplCacheErr = nil, nil
}

type protocolReloadProxy struct {
	ProxyManager
	reloads, reconciles int
	reloadErr           error
}

func (p *protocolReloadProxy) CheckConfig(string) error { return nil }

func (p *protocolReloadProxy) Reload() error {
	p.reloads++
	return p.reloadErr
}

func (p *protocolReloadProxy) Reconcile(*RenderingData) error {
	p.reconciles++
	return nil
}

func setupProtocolSync(t *testing.T) func(string) {
	t.Helper()
	initTestGlobals()
	config.DroveNamespaces = []DroveNamespace{{Name: "default"}}
	setupDataManager()
	return func(protocol string) {
		t.Helper()
		group := HostGroup{Hosts: []Host{{Host: "127.0.0.1", Port: 8080, PortType: "http"}}}
		if protocol != "" {
			group.Tags = map[string]string{"server_protocol": protocol}
		}
		app := App{Vhost: "payments", Hosts: group.Hosts, Groups: map[string]HostGroup{"payments": group}}
		if err := db.UpdateApps("default", map[string]App{"payments": app}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProtocolReloadLifecycle(t *testing.T) {
	setProtocol := setupProtocolSync(t)
	oldPath, oldTemplate := ConfigPath, templatePath
	t.Cleanup(func() {
		ConfigPath, templatePath = oldPath, oldTemplate
		resetTestTemplateCache()
	})
	ConfigPath = filepath.Join(t.TempDir(), "haproxy.cfg")
	templatePath = filepath.Join("..", "examples", "haproxy.tmpl")
	proxy := &protocolReloadProxy{ProxyManager: GlobalProxyManager}
	GlobalProxyManager = proxy
	for _, step := range []struct {
		protocol string
		fail     bool
		reloads  int
		applied  string
	}{
		{"http", false, 1, "http"},
		{"grpc", true, 2, "http"},
		{"grpc", false, 3, "grpc"},
		{" GRPC ", false, 3, "grpc"},
		{"", false, 4, ""},
		{"", false, 4, ""},
	} {
		setProtocol(step.protocol)
		proxy.reloadErr = nil
		if step.fail {
			proxy.reloadErr = fmt.Errorf("simulated reload failure")
		}
		if err := reload(); err != proxy.reloadErr {
			t.Fatalf("step %+v: unexpected reload result: %v", step, err)
		}
		got := db.ReadLastKnownBackendProtocols()
		if proxy.reloads != step.reloads || got["payments/payments"] != step.applied || (step.applied == "" && len(got) != 0) {
			t.Fatalf("step %+v: got %d reloads, applied %v", step, proxy.reloads, got)
		}
	}
	if proxy.reconciles != 5 {
		t.Fatalf("expected reconciliation only after successful syncs, got %d", proxy.reconciles)
	}
}

func TestNginxIgnoresProtocolChanges(t *testing.T) {
	setProtocol := setupProtocolSync(t)
	config.ProxyPlatform = "nginx"
	proxy := &protocolReloadProxy{ProxyManager: &NginxProxyManager{config: &config}}
	GlobalProxyManager = proxy
	if err := db.UpdateLastKnownBackends(map[string]bool{"payments": true}); err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{"http", "grpc", ""} {
		setProtocol(protocol)
		var data RenderingData
		createRenderingData(&data)
		if len(data.currentBackendProtocols) != 0 {
			t.Fatalf("NGINX collected protocols: %v", data.currentBackendProtocols)
		}
		if err := reload(); err != nil {
			t.Fatal(err)
		}
	}
	if proxy.reloads != 0 || proxy.reconciles != 3 {
		t.Fatalf("got %d reloads, %d reconciles", proxy.reloads, proxy.reconciles)
	}
}

func TestProtocolWarningWithReloadDisabled(t *testing.T) {
	setProtocol := setupProtocolSync(t)
	oldDisabled, oldOutput := ConfigReloadDisabled, logger.Out
	t.Cleanup(func() {
		ConfigReloadDisabled = oldDisabled
		logger.SetOutput(oldOutput)
	})
	ConfigReloadDisabled = true
	config.HaproxyDisableLargeBackendCountOptimisation = true
	GlobalProxyManager = &HAProxyManager{config: &config, apiManager: &HaproxyManager{client: &fakeHaproxyRuntimeClient{}}}
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	for i, protocol := range []string{"", "grpc", " GRPC ", ""} {
		logs.Reset()
		setProtocol(protocol)
		if err := reload(); err != nil {
			t.Fatal(err)
		}
		warned := strings.Contains(logs.String(), "reload HAProxy manually")
		if warned != (i == 1 || i == 3) {
			t.Fatalf("unexpected warning for sync %d: %s", i, logs.String())
		}
		if len(db.ReadLastKnownBackendProtocols()) != 0 {
			t.Fatal("runtime sync recorded a protocol as applied by a reload")
		}
	}
}

func TestHaproxyTemplatesRenderServerProtocolGRPC(t *testing.T) {
	initTestGlobals()
	templates := []string{
		filepath.Join("..", "examples", "haproxy.tmpl"),
		filepath.Join("..", "examples", "haproxy.tmpl_header_based_routing"),
	}

	data := &RenderingData{
		Xproxy:                               "test-proxy",
		HaproxySocketAddr:                    "/run/haproxy/admin.sock",
		HaproxyServerNamePrefix:              "server",
		HaproxyServerNameHostPortSeparator:   "_",
		HaproxyBackendNameSeparator:          "_",
		HaproxyAddServerAttributesString:     "on-marked-down shutdown-sessions",
		HaproxyAddServerSSLAttributesString:  "ssl verify none",
		HaproxyAddServerGRPCAttributesString: "proto h2",
		Apps: map[string]App{
			"grpc-http.example.com": {
				ID:    "grpc-http.example.com",
				Vhost: "grpc-http.example.com",
				Tags:  map[string]string{"server_protocol": " grpc "},
				Hosts: []Host{{Host: "10.0.0.1", Port: 50051, PortType: "http"}},
				Groups: map[string]HostGroup{
					"default": {
						Tags:  map[string]string{"server_protocol": "   "},
						Hosts: []Host{{Host: "10.0.0.1", Port: 50051, PortType: "http"}},
					},
				},
			},
			"grpc-https.example.com": {
				ID:    "grpc-https.example.com",
				Vhost: "grpc-https.example.com",
				Tags:  map[string]string{"server_protocol": "GRPC"},
				Hosts: []Host{{Host: "10.0.0.2", Port: 50051, PortType: "https"}},
				Groups: map[string]HostGroup{
					"default": {
						Tags:  map[string]string{"server_protocol": " GRPC "},
						Hosts: []Host{{Host: "10.0.0.2", Port: 50051, PortType: "https"}},
					},
				},
			},
			"plain-nil-tags.example.com": {
				ID:    "plain-nil-tags.example.com",
				Vhost: "plain-nil-tags.example.com",
				Tags:  nil,
				Hosts: []Host{{Host: "10.0.0.3", Port: 8080, PortType: "http"}},
				Groups: map[string]HostGroup{
					"default": {
						Tags:  nil,
						Hosts: []Host{{Host: "10.0.0.3", Port: 8080, PortType: "http"}},
					},
				},
			},
		},
	}

	for _, tmplFile := range templates {
		t.Run(filepath.Base(tmplFile), func(t *testing.T) {
			t.Cleanup(resetTestTemplateCache)
			tmpl, err := getTmpl(tmplFile)
			if err != nil {
				t.Fatalf("ParseFiles(%s) failed: %v", tmplFile, err)
			}
			var buf bytes.Buffer
			if err := tmpl.Execute(&buf, data); err != nil {
				t.Fatalf("Execute(%s) failed: %v", tmplFile, err)
			}
			out := buf.String()

			wantHTTPGrpc := "server server_10.0.0.1_50051 10.0.0.1:50051 on-marked-down shutdown-sessions proto h2"
			if !strings.Contains(out, wantHTTPGrpc) {
				t.Fatalf("template %s missing expected HTTP+gRPC line %q\noutput:\n%s", tmplFile, wantHTTPGrpc, out)
			}
			wantHTTPSGrpc := "server server_10.0.0.2_50051 10.0.0.2:50051 on-marked-down shutdown-sessions ssl verify none proto h2"
			if !strings.Contains(out, wantHTTPSGrpc) {
				t.Fatalf("template %s missing expected HTTPS+gRPC line %q\noutput:\n%s", tmplFile, wantHTTPSGrpc, out)
			}
			wantPlain := "server server_10.0.0.3_8080 10.0.0.3:8080 on-marked-down shutdown-sessions\n"
			if !strings.Contains(out, wantPlain) {
				t.Fatalf("template %s missing expected plain HTTP line %q\noutput:\n%s", tmplFile, wantPlain, out)
			}
		})
	}
}

func TestBackwardCompatibilitySnapshotAndNginxTemplates(t *testing.T) {
	initTestGlobals()

	// 1. Old datamanager-state.json snapshot without last_known_backend_protocols loads cleanly.
	oldSnapshotJSON := `{
		"namespaces": {},
		"last_known_vhosts": {"Vhosts": {"app.example.com": true}},
		"last_known_backends": {"app.example.com": true}
	}`
	var oldSnap DataManagerSnapshot
	if err := json.Unmarshal([]byte(oldSnapshotJSON), &oldSnap); err != nil {
		t.Fatalf("failed to unmarshal legacy snapshot: %v", err)
	}
	dm := NewDataManager("test", "nginx", "{{", "}}", 0, "1s", "0s", "", "", "", "", "", "", "", false)
	dm.ImportSnapshot(oldSnap)
	if protocols := dm.ReadLastKnownBackendProtocols(); len(protocols) != 0 {
		t.Fatalf("expected empty LastKnownBackendProtocols from legacy snapshot, got %v", protocols)
	}

	// 2. Empty LastKnownBackendProtocols is omitted in JSON serialization.
	exported, err := json.Marshal(dm.ExportSnapshot())
	if err != nil {
		t.Fatalf("failed to marshal snapshot: %v", err)
	}
	if strings.Contains(string(exported), "last_known_backend_protocols") {
		t.Fatalf("expected last_known_backend_protocols to be omitted when empty, got: %s", string(exported))
	}

	// 3. Existing NGINX templates render cleanly with Apps carrying server_protocol tags.
	nginxTemplates := []string{
		"nginx-header.tmpl",
		filepath.Join("..", "examples", "nginx.tmpl"),
	}
	data := &RenderingData{
		Xproxy:     "nginx-proxy",
		Namespaces: map[string]NamespaceRenderingData{},
		Apps: map[string]App{
			"grpc.example.com": {
				ID:    "grpc.example.com",
				Vhost: "grpc.example.com",
				Tags:  map[string]string{"server_protocol": "grpc"},
				Hosts: []Host{{Host: "10.0.0.1", Port: 50051, PortType: "http"}},
				Groups: map[string]HostGroup{
					"grpc.example.com": {
						Tags:  map[string]string{"server_protocol": "grpc"},
						Hosts: []Host{{Host: "10.0.0.1", Port: 50051, PortType: "http"}},
					},
				},
			},
		},
	}
	funcMap := template.FuncMap{
		"datetime": func() string { return "2026-01-01" },
		"hostport": func(host string, port any) string { return net.JoinHostPort(host, fmt.Sprint(port)) },
	}
	for _, tmplFile := range nginxTemplates {
		tmpl, err := template.New(filepath.Base(tmplFile)).Funcs(funcMap).ParseFiles(tmplFile)
		if err != nil {
			t.Fatalf("ParseFiles(%s) failed: %v", tmplFile, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			t.Fatalf("Execute(%s) failed: %v", tmplFile, err)
		}
		if !strings.Contains(buf.String(), "server 10.0.0.1:50051;") {
			t.Fatalf("nginx template %s missing expected upstream server line", tmplFile)
		}
	}
}
