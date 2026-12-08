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

	"github.com/nickheyer/icebath/v2/internal/config"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Kind of server llama.cpp discovery probes
const LlamaCpp = "llama.cpp"

// Default llama-server port checked alongside configured detect_ports
var usualPorts = []int{8080}

// A llama.cpp server a user runs on this computer
type Server struct {
	Kind string
	// Address of its OpenAI style API, and its port
	Address string
	Port    int
	// Models it serves, and those it holds in memory where it says
	Models, Loaded []string
	// It asks for a key, so its models are not listed without one
	Keyed bool
	// Provider of the profile at its address, empty for none
	Provider string
	// Remote host and port when not on loopback; empty for this computer
	Host string
}

// Where the server is, as a user reads it
func (s Server) Where() string {
	if s.Host != "" {
		return "at " + s.Host
	}
	return "on port " + strconv.Itoa(s.Port)
}

// A place a llama.cpp server may answer
type spot struct {
	root   string
	port   int
	host   string
	client *http.Client
}

// Answer of a request to a server, its status and body. Status 0 when it did not answer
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
					if resident[m.Status.Value] {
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

// Models an OpenAI style server lists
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

// Ports looked at: the default llama-server port and configured extra ports, excluding icebath's own managed server port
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

// Other llama.cpp servers running on this computer beside icebath's own, each with the profile provider at its address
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

// The server of the port: one of this computer before any remote host at that port. false for none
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

// Whether an address is the computer and port
func sameHost(address, host string) bool {
	parsed, err := url.Parse(address)
	return err == nil && strings.EqualFold(parsed.Host, host)
}

// Whether an address is this computer at the port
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
		return provider.Instance{}, fmt.Errorf("The profile has the provider %s at %s already.", s.Provider, s.Address)
	}
	title := LlamaCpp + " " + s.Where()
	return e.providers.Add(cfg, llamacppconfig.Name, "", title, s.Address)
}
