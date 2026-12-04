package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Kinds of server a user runs models on
const (
	LlamaCpp = "llama.cpp"
	LMStudio = "LM Studio"
	Ollama   = "Ollama"
	VLLM     = "vLLM"
)

// Ports each kind of server listens on unless told otherwise
var usualPorts = []int{8080, 1234, 11434, 8000}

// A server of models a user runs on this computer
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
	// Computer it runs on and its port, as OLLAMA_HOST names another one. Empty for this computer
	Host string
}

// Where the server is, as a user reads it: its port of this computer, or the computer and port OLLAMA_HOST names
func (s Server) Where() string {
	if s.Host != "" {
		return "at " + s.Host
	}
	return "on port " + strconv.Itoa(s.Port)
}

// A place a server may answer: its root address and port, the other computer it is on, empty for this one, and the client that asks it
type spot struct {
	root   string
	port   int
	host   string
	client *http.Client
}

// Address of Ollama as OLLAMA_HOST writes it, read by Ollama's own rules (envconfig.Host of github.com/ollama/ollama, fetched Dec 1,
// 2026): http and port 11434 with no scheme, port 80 or 443 for a scheme named without one, a bare IP address its host, a path kept, and
// ollama.com as https://ollama.com:443. A host that listens on every interface, 0.0.0.0 or ::, is reached at this computer's loopback.
// False when the variable is not set
func OllamaHost(value string) (*url.URL, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	port := "11434"
	scheme, hostport, named := strings.Cut(value, "://")
	switch {
	case !named:
		scheme, hostport = "http", value
		if value == "ollama.com" {
			scheme, hostport = "https", "ollama.com:443"
		}
	case scheme == "http":
		port = "80"
	case scheme == "https":
		port = "443"
	}
	hostport, path, _ := strings.Cut(hostport, "/")
	host, given, err := net.SplitHostPort(hostport)
	if err != nil {
		host, given = "127.0.0.1", port
		if ip := net.ParseIP(strings.Trim(hostport, "[]")); ip != nil {
			host = ip.String()
		} else if hostport != "" {
			host = hostport
		}
	}
	if n, err := strconv.ParseInt(given, 10, 32); err != nil || n < 0 || n > 65535 {
		given = port
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil {
			host = "::1"
		}
	}
	return &url.URL{Scheme: scheme, Host: net.JoinHostPort(host, given), Path: path}, true
}

// Whether a host is this computer: a loopback address or localhost
func here(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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

// The server at a place, by the routes only its kind answers. false when nothing answers there as one
func probe(ctx context.Context, at spot) (Server, bool) {
	root := at.root
	s := Server{Address: root + "/v1", Port: at.port, Host: at.host}
	if code, data := ask(ctx, at.client, root+"/api/tags"); code == http.StatusOK {
		var tags struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if json.Unmarshal(data, &tags) == nil && tags.Models != nil {
			s.Kind = Ollama
			for _, m := range tags.Models {
				s.Models = append(s.Models, m.Name)
			}
			if code, data := ask(ctx, at.client, root+"/api/ps"); code == http.StatusOK {
				var ps struct {
					Models []struct {
						Name string `json:"name"`
					} `json:"models"`
				}
				if json.Unmarshal(data, &ps) == nil {
					for _, m := range ps.Models {
						s.Loaded = append(s.Loaded, m.Name)
					}
				}
			}
			return s, true
		}
	}
	if code, data := ask(ctx, at.client, root+"/api/v1/models"); code == http.StatusOK || code == http.StatusUnauthorized {
		var listed struct {
			Models []struct {
				Key       string `json:"key"`
				Type      string `json:"type"`
				Instances []any  `json:"loaded_instances"`
			} `json:"models"`
		}
		if code == http.StatusUnauthorized {
			s.Kind, s.Keyed = LMStudio, true
			return s, true
		}
		if json.Unmarshal(data, &listed) == nil && listed.Models != nil {
			s.Kind = LMStudio
			for _, m := range listed.Models {
				if strings.EqualFold(m.Type, "embedding") {
					continue
				}
				s.Models = append(s.Models, m.Key)
				if len(m.Instances) > 0 {
					s.Loaded = append(s.Loaded, m.Key)
				}
			}
			return s, true
		}
	}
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
	if code, data := ask(ctx, at.client, root+"/version"); code == http.StatusOK {
		var version struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(data, &version) == nil && version.Version != "" {
			s.Kind = VLLM
			s.Models = openAIModels(ctx, at.client, root)
			s.Loaded = slices.Clone(s.Models)
			return s, true
		}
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

// Ports looked at: the usual ones, those the settings add and those named beside them, the managed server's left out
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

// Places looked at: the ports of this computer, the one OLLAMA_HOST of the profile's environment names among them, and the other computer
// it names, asked through the proxy of that environment. Ollama's own service at ollama.com is the provider of its own kind, not looked at
func (e *Engine) spots(cfg *config.Config) []spot {
	var named []int
	var rest []spot
	if address, set := OllamaHost(cfg.Getenv("OLLAMA_HOST")); set && !strings.EqualFold(address.Hostname(), "ollama.com") {
		port, _ := strconv.Atoi(address.Port())
		root := strings.TrimRight(address.String(), "/")
		switch {
		case !here(address.Hostname()):
			rest = append(rest, spot{root: root, port: port, host: address.Host, client: httpx.Client(cfg.Getenv, 2*time.Second)})
		case address.Scheme == "http" && address.Path == "":
			named = append(named, port)
		default:
			// Ollama behind a server of this computer that takes it under a path or over https
			rest = append(rest, spot{root: root, port: port, client: local})
		}
	}
	var out []spot
	for _, port := range e.detectPorts(named...) {
		out = append(out, spot{root: "http://127.0.0.1:" + strconv.Itoa(port), port: port, client: local})
	}
	return append(out, rest...)
}

// Other servers of models beside icebath's own: those that run on this computer, and the Ollama OLLAMA_HOST names on another, each with
// the provider of the profile at its address
func (e *Engine) Servers(ctx context.Context, cfg *config.Config) []Server {
	spots := e.spots(cfg)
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

// The server of the port: one of this computer before the one OLLAMA_HOST names on another computer at that port. false for none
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

// Adds a server a user runs to the profile as a provider: a llama.cpp one of the kind of the local models at its own address, otherwise of
// the kind whose own address it is, such as LM Studio's, otherwise of the kind that takes any address. One OLLAMA_HOST names on another
// computer is of the last
func (e *Engine) AddServer(cfg *config.Config, s Server) (provider.Instance, error) {
	if s.Provider != "" {
		return provider.Instance{}, fmt.Errorf("The profile has the provider %s at %s already.", s.Provider, s.Address)
	}
	kind := ""
	switch {
	case s.Kind == LlamaCpp && s.Host == "":
		kind = llamacppconfig.Name
	default:
		for _, spec := range e.providers.Specs() {
			if s.Host == "" && spec.Local && spec.BaseURL != "" && samePort(spec.BaseURL, s.Port) {
				kind = spec.Name
				break
			}
		}
		if kind == "" {
			for _, spec := range e.providers.Specs() {
				if spec.Local && spec.BaseURL == "" && spec.Auth == provider.AuthNone && !spec.Hidden {
					kind = spec.Name
					break
				}
			}
		}
	}
	if kind == "" {
		server := "this server"
		if s.Kind != "" {
			server = "this " + s.Kind + " server"
		}
		return provider.Instance{}, fmt.Errorf("No kind of provider takes %s.", server)
	}
	// An unknown server takes the name of the provider kind that serves it
	named := s.Kind
	if named == "" {
		named = kind
		if spec, ok := e.providers.Spec(kind); ok {
			named = cmp.Or(spec.DisplayName, spec.Name)
		}
	}
	title := named + " " + s.Where()
	return e.providers.Add(cfg, kind, "", title, s.Address)
}
