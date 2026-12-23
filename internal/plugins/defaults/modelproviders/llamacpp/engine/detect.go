package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// LlamaCpp identifies discovered llama.cpp servers.
const LlamaCpp = "llama.cpp"

// Default llama-server port scanned alongside configured detect_ports.
var usualPorts = []int{8080}

// Server describes a user-managed llama.cpp server discovered on loopback or a remote host.
type Server struct {
	Kind string
	// OpenAI-compatible API base URL and TCP port.
	Address string
	Port    int
	// Served model IDs and currently loaded model IDs.
	Models, Loaded []string
	// True when the server requires an API key.
	Keyed bool
	// Configured provider ID matching this address, or empty if unregistered.
	Provider string
	// Remote host and port for non-loopback servers. Empty for local servers.
	Host string
}

// Where returns a human-readable location string for the server.
func (s Server) Where() string {
	if s.Host != "" {
		return "at " + s.Host
	}
	return "on port " + strconv.Itoa(s.Port)
}

// spot is a candidate llama.cpp server address to probe.
type spot struct {
	root   string
	port   int
	host   string
	client *http.Client
}

// ask sends a GET request and returns the HTTP status and body, or status 0 on error.
func ask(ctx context.Context, client *http.Client, address string) (int, []byte) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, nil
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	return response.StatusCode, data
}

// probe checks whether a llama.cpp server answers at at.
func probe(ctx context.Context, at spot) (Server, bool) {
	root := at.root
	s := Server{Address: root + "/v1", Port: at.port, Host: at.host}
	if code, data := ask(ctx, at.client, root+"/props"); code == http.StatusUnauthorized ||
		code == http.StatusOK && strings.Contains(string(data), "default_generation_settings") {
		s.Kind, s.Keyed = LlamaCpp, code == http.StatusUnauthorized
		if s.Keyed {
			return s, true
		}
		if code, data := ask(ctx, at.client, root+"/models"); code == http.StatusOK {
			var router struct {
				Data []struct {
					ID     string `json:"id"`
					Status struct {
						Value string `json:"value"`
					} `json:"status"`
				} `json:"data"`
			}
			if json.Unmarshal(data, &router) == nil && router.Data != nil {
				for _, m := range router.Data {
					s.Models = append(s.Models, m.ID)
					if resident(m.Status.Value) {
						s.Loaded = append(s.Loaded, m.ID)
					}
				}
				return s, true
			}
		}
		s.Models = openAIModels(ctx, at.client, root)
		s.Loaded = slices.Clone(s.Models)
		return s, true
	}
	return Server{}, false
}

// openAIModels fetches model IDs from an OpenAI-compatible /v1/models endpoint.
func openAIModels(ctx context.Context, client *http.Client, root string) []string {
	code, data := ask(ctx, client, root+"/v1/models")
	if code != http.StatusOK {
		return nil
	}
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &listed) != nil {
		return nil
	}
	var out []string
	for _, m := range listed.Data {
		out = append(out, m.ID)
	}
	return out
}

// detectPorts returns sorted unique ports to probe, excluding icebath's managed server port.
func (e *Engine) detectPorts(named ...int) []int {
	ports := append(slices.Clone(usualPorts), named...)
	for _, word := range e.config.GetStringSlice(llamacppconfig.DetectPorts) {
		if n, err := strconv.Atoi(strings.TrimSpace(word)); err == nil && n > 0 && n < 65536 {
			ports = append(ports, n)
		}
	}
	slices.Sort(ports)
	ports = slices.Compact(ports)
	managed := e.port()
	if r, ok := e.Running(); ok {
		managed = r.Port
	}
	return slices.DeleteFunc(ports, func(p int) bool { return p == managed })
}

func (e *Engine) spots() []spot {
	var out []spot
	for _, port := range e.detectPorts() {
		out = append(out, spot{root: "http://127.0.0.1:" + strconv.Itoa(port), port: port, client: local})
	}
	return out
}

// Servers probes configured ports for unmanaged llama.cpp servers and matches them to configured providers.
func (e *Engine) Servers(ctx context.Context, cfg *config.Config) []Server {
	spots := e.spots()
	found := make([]*Server, len(spots))
	var wait sync.WaitGroup
	for i, at := range spots {
		wait.Go(func() {
			if s, ok := probe(ctx, at); ok {
				found[i] = &s
			}
		})
	}
	wait.Wait()
	instances := e.providers.Instances(cfg)
	var out []Server
	for _, s := range found {
		if s == nil {
			continue
		}
		for _, instance := range instances {
			if s.Host == "" && samePort(instance.Spec.BaseURL, s.Port) || s.Host != "" && sameHost(instance.Spec.BaseURL, s.Host) {
				s.Provider = instance.ID
				break
			}
		}
		out = append(out, *s)
	}
	return out
}

// OnPort finds a server on port, preferring local over remote servers.
func OnPort(servers []Server, port int) (Server, bool) {
	for _, remote := range []bool{false, true} {
		for _, s := range servers {
			if s.Port == port && (s.Host != "") == remote {
				return s, true
			}
		}
	}
	return Server{}, false
}

// sameHost reports whether address uses the given host.
func sameHost(address, host string) bool {
	parsed, err := url.Parse(address)
	return err == nil && strings.EqualFold(parsed.Host, host)
}

// samePort reports whether address points to loopback on port.
func samePort(address string, port int) bool {
	parsed, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	return (host == "127.0.0.1" || host == "localhost" || host == "::1") && parsed.Port() == strconv.Itoa(port)
}

// AddServer adds a discovered llama.cpp server to the profile as a llamacpp provider.
func (e *Engine) AddServer(cfg *config.Config, s Server) (provider.Instance, error) {
	if s.Provider != "" {
		return provider.Instance{}, fmt.Errorf("Provider %s is already configured at %s.", s.Provider, s.Address)
	}
	title := LlamaCpp + " " + s.Where()
	return e.providers.Add(cfg, llamacppconfig.Name, "", title, s.Address)
}
