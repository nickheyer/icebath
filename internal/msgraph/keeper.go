package msgraph

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	graph "github.com/nickheyer/icebath/v2/pkg/msgraph"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a certificate of resource data is used for new subscriptions before a new one takes its place
const certificateTurn = 180 * 24 * time.Hour

// reauthorizeGap is the minimum time Graph requires between a subscription's renewal and its reauthorization
const reauthorizeGap = 10 * time.Minute

// A subscription as Graph answers it
type remote struct {
	ID        string    `json:"id"`
	Resource  string    `json:"resource"`
	Change    string    `json:"changeType"`
	Address   string    `json:"notificationUrl"`
	Lifecycle string    `json:"lifecycleNotificationUrl"`
	Expires   time.Time `json:"expirationDateTime"`
	State     string    `json:"clientState"`
	Data      bool      `json:"includeResourceData"`
	Cert      string    `json:"encryptionCertificateId"`
}

// The address Graph posts the notifications of the profile to: the one the settings name, otherwise the server's public address with the
// profile's path to the receiver. Empty when neither is set
func (g *Graph) Address(cfg *config.Config) string {
	if address := strings.TrimSpace(cfg.GetString(msgraphconfig.NotificationURL)); address != "" {
		return address
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), "/")
	if base == "" {
		return ""
	}
	return base + "/p/" + url.PathEscape(cfg.Profile()) + msgraphconfig.NotifyPath
}

// Why Graph can't post to the address of the profile, in words a user reads. Empty when it can
func (g *Graph) Unaddressed(cfg *config.Config) string {
	address := g.Address(cfg)
	switch {
	case address == "":
		return "Microsoft has no address for notifications. Set the server's Public address, or Notification address under " +
			"Microsoft Graph."
	case !strings.HasPrefix(address, "https://"):
		return "Microsoft posts only to https addresses, and " + address + " is not one."
	}
	return ""
}

// The secret a new subscription carries: the one the settings name, otherwise one made for it alone, 43 characters of the 128 Graph takes
func secretFor(cfg *config.Config) (string, error) {
	if secret := strings.TrimSpace(cfg.GetString(msgraphconfig.ClientState)); secret != "" {
		return secret, nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// The changes of a want as Graph takes them, comma separated
func changeOf(want Want) string {
	changes, _ := graph.ChangesOf(want.Resource, want.Changes)
	return strings.Join(changes, ",")
}

// How near its end a subscription of the resource is renewed: as the settings say, never past half of how long it may last
func renewIn(cfg *config.Config, resource string, data bool) time.Duration {
	return min(cfg.GetDuration(msgraphconfig.RenewWithin), graph.Longest(resource, data)/2)
}

// The certificate new subscriptions with resource data are encrypted for, made when there is none or the newest is old. Made is whether
// it was made now
func newestCertificate(state *State) (graph.Certificate, bool, error) {
	if n := len(state.Certificates); n > 0 && time.Since(state.Certificates[n-1].Made) < certificateTurn {
		return state.Certificates[n-1], false, nil
	}
	cert, err := graph.NewCertificate("icebath-"+strs.Random(12), time.Now())
	if err != nil {
		return graph.Certificate{}, false, fmt.Errorf("A certificate for Microsoft Graph resource data could not be created: %w", err)
	}
	return cert, true, nil
}

// What one look at the subscriptions of a profile found and did
type Upkeep struct {
	// Subscriptions Graph has of the app, and those of them the profile keeps
	Remote, Ours int
	// Made, renewed, let go of and lost by Graph, and those due to be renewed, by id or resource
	Made, Renewed, Removed, Lost, Due []string
	// What failed, a sentence each
	Problems []string
}

// Looks at the subscriptions of the profile: those its features keep are made where none tells of their resource, renewed as their end
// nears by as long as Graph lets each resource last, made again where Graph lost or removed them or a feature changed what it asks of
// them. One no feature wants any more is deleted at Graph. Only looks, changing nothing, when dry. One icebath of this computer keeps a
// profile's subscriptions at a time
func (g *Graph) Keep(ctx context.Context, cfg *config.Config, dry bool) (Upkeep, error) {
	if dry {
		return g.keep(ctx, cfg, true)
	}
	release, free, err := fsx.TryLock(keepLock(cfg))
	if err != nil {
		return Upkeep{}, err
	}
	if !free {
		return Upkeep{}, errors.New("Another icebath on this computer is updating the Microsoft Graph subscriptions. Try again " +
			"in a moment.")
	}
	defer release()
	return g.keep(ctx, cfg, false)
}

func (g *Graph) keep(ctx context.Context, cfg *config.Config, dry bool) (Upkeep, error) {
	var out Upkeep
	wants := g.Registry.Wants(cfg)
	state, err := load(cfg)
	if err != nil {
		return out, err
	}
	if len(wants) == 0 && len(state.Subscriptions) == 0 {
		return out, nil
	}
	refused := map[string]Refusal{}
	settle := func() error {
		if dry {
			return nil
		}
		return update(ctx, cfg, func(kept *State) error {
			kept.Refused, kept.Kept, kept.Problems = refused, time.Now().UTC(), out.Problems
			return nil
		})
	}
	client, err := g.Client(cfg)
	if err != nil {
		out.Problems = append(out.Problems, err.Error())
		for _, want := range wants {
			refused[want.Owner] = Refusal{Owner: want.Owner, Title: want.Title, Resource: want.Resource, Problem: err.Error(), At: time.Now()}
		}
		return out, errors.Join(err, settle())
	}
	listed, err := client.Collect(ctx, "/subscriptions", nil)
	if err != nil {
		out.Problems = append(out.Problems, "Microsoft Graph did not list the app's subscriptions: "+err.Error())
		return out, errors.Join(err, settle())
	}
	remotes := map[string]remote{}
	for _, raw := range listed {
		var r remote
		if json.Unmarshal(raw, &r) == nil && r.ID != "" {
			remotes[r.ID] = r
		}
	}
	out.Remote = len(remotes)
	address := g.Address(cfg)
	// What Graph says of the subscriptions kept: when each ends, and those it no longer has
	for id, kept := range state.Subscriptions {
		switch _, ok := remotes[id]; {
		case !ok && kept.Status != Missing:
			out.Lost = append(out.Lost, id)
		case ok:
			out.Ours++
		}
	}
	if !dry {
		err := update(ctx, cfg, func(kept *State) error {
			for id, s := range kept.Subscriptions {
				r, ok := remotes[id]
				switch {
				case !ok && s.Status != Removed:
					s.Status = Missing
				case !ok:
				case r.Expires.After(time.Now()):
					s.Expires, s.Status = r.Expires, Active
				default:
					s.Expires, s.Status = r.Expires, Expired
				}
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		if state, err = load(cfg); err != nil {
			return out, err
		}
	}
	wanted := map[string]bool{}
	for _, want := range wants {
		wanted[want.Owner] = true
		change := changeOf(want)
		var current *Subscription
		for _, kept := range state.Subscriptions {
			if kept.Owner == want.Owner && (current == nil || kept.Expires.After(current.Expires)) {
				current = kept
			}
		}
		// Another of the owner beside the newest is one a change of the want could not let go of: it is let go of now, so it neither tells
		// of the resource twice nor stays among the subscriptions Graph lost for good
		for id, kept := range state.Subscriptions {
			if kept.Owner != want.Owner || kept == current {
				continue
			}
			out.Removed = append(out.Removed, id)
			if dry {
				continue
			}
			var err error
			if _, live := remotes[id]; live {
				err = g.Remove(ctx, cfg, id)
			} else {
				err = g.forget(ctx, cfg, id)
			}
			if err != nil {
				out.Problems = append(out.Problems, "Deleting the old "+want.Title+" subscription "+id+" failed: "+err.Error())
			}
			delete(remotes, id)
		}
		same := current != nil && strings.EqualFold(current.Resource, want.Resource) && current.Change == change && current.Data == want.Data &&
			current.Address == address
		if current != nil && same && current.Live() {
			if time.Until(current.Expires) > renewIn(cfg, want.Resource, want.Data) {
				continue
			}
			out.Due = append(out.Due, current.ID)
			if dry {
				continue
			}
			if _, err := g.Renew(ctx, cfg, current.ID, time.Time{}); err != nil {
				out.Problems = append(out.Problems, "Renewing the subscription for "+want.Title+" failed: "+err.Error())
				refused[want.Owner] = Refusal{Owner: want.Owner, Title: want.Title, Resource: want.Resource, Problem: err.Error(),
					At: time.Now()}
				continue
			}
			out.Renewed = append(out.Renewed, current.ID)
			continue
		}
		if problem := g.Unaddressed(cfg); problem != "" {
			out.Problems = append(out.Problems, problem)
			refused[want.Owner] = Refusal{Owner: want.Owner, Title: want.Title, Resource: want.Resource, Problem: problem, At: time.Now()}
			continue
		}
		out.Made = append(out.Made, want.Resource)
		if dry {
			continue
		}
		// One that no longer tells of what the feature asks is let go of first, as Graph keeps one subscription per resource and change
		if current != nil {
			var err error
			if _, live := remotes[current.ID]; live {
				err = g.Remove(ctx, cfg, current.ID)
			} else {
				err = g.forget(ctx, cfg, current.ID)
			}
			if err != nil {
				out.Problems = append(out.Problems, "Deleting the old "+want.Title+" subscription failed: "+err.Error())
			}
			delete(remotes, current.ID)
		}
		if _, err := g.subscribe(ctx, cfg, client, want, address, remotes); err != nil {
			g.tell(Told{Kind: ToldFailed, Outcome: "subscribe", Count: 1})
			out.Made = out.Made[:len(out.Made)-1]
			out.Problems = append(out.Problems, "Subscribing "+want.Title+" to "+want.Resource+" failed: "+err.Error())
			refused[want.Owner] = Refusal{Owner: want.Owner, Title: want.Title, Resource: want.Resource, Problem: err.Error(), At: time.Now()}
		}
	}
	// What no feature wants any more is deleted at Graph and forgotten
	for id, kept := range state.Subscriptions {
		if wanted[kept.Owner] {
			continue
		}
		out.Removed = append(out.Removed, id)
		if dry {
			continue
		}
		if err := g.Remove(ctx, cfg, id); err != nil {
			out.Problems = append(out.Problems, "Deleting the subscription "+id+" no feature keeps failed: "+err.Error())
		}
	}
	if !dry {
		if err := g.prune(ctx, cfg); err != nil {
			out.Problems = append(out.Problems, "Unused certificates could not be deleted: "+err.Error())
		}
	}
	return out, settle()
}

// Makes the subscription the want asks for at the address, or takes over the one Graph has of its resource and change at that address
// when Graph refuses a second. The subscription kept
func (g *Graph) subscribe(ctx context.Context, cfg *config.Config, client *Client, want Want, address string,
	remotes map[string]remote) (Subscription, error) {
	change := changeOf(want)
	secret, err := secretFor(cfg)
	if err != nil {
		return Subscription{}, err
	}
	ends := graph.Until(want.Resource, want.Data, time.Now())
	body := map[string]any{"changeType": change, "notificationUrl": address, "lifecycleNotificationUrl": address,
		"resource": want.Resource, "expirationDateTime": ends.Format(time.RFC3339), "clientState": secret,
		"latestSupportedTlsVersion": "v1_2"}
	certificate := ""
	if want.Data {
		var cert graph.Certificate
		err := update(ctx, cfg, func(state *State) error {
			newest, made, problem := newestCertificate(state)
			if problem != nil {
				return problem
			}
			if made {
				state.Certificates = append(state.Certificates, newest)
			}
			cert = newest
			return nil
		})
		if err != nil {
			return Subscription{}, err
		}
		certificate = cert.ID
		body["includeResourceData"] = true
		body["encryptionCertificate"] = cert.Encoded()
		body["encryptionCertificateId"] = cert.ID
	}
	var made remote
	err = client.Send(ctx, http.MethodPost, "/subscriptions", body, &made)
	if StatusOf(err) == http.StatusConflict {
		// Graph keeps one subscription of the app per resource and change: one made earlier for this address, whose secret Graph tells, is
		// taken over
		for _, r := range remotes {
			if strings.EqualFold(r.Resource, want.Resource) && r.Change == change && r.Address == address && r.State != "" {
				made, secret, err = r, r.State, nil
				break
			}
		}
		if err != nil {
			return Subscription{}, errors.New("Graph allows one subscription to " + want.Resource + " per app, and this app's subscription posts to " +
				"another address, possibly another profile. Give this profile a separate app registration under Microsoft Graph.")
		}
	}
	if err != nil {
		return Subscription{}, err
	}
	if made.ID == "" {
		return Subscription{}, errors.New("Microsoft Graph answered the subscription with no id.")
	}
	kept := Subscription{ID: made.ID, Owner: want.Owner, Title: want.Title, Resource: want.Resource, Change: change, Data: want.Data,
		Address: address, Lifecycle: address, Secret: secret, Certificate: cmp.Or(made.Cert, certificate),
		Expires: cmp.Or(made.Expires, ends), Made: time.Now().UTC(), Status: Active}
	err = update(ctx, cfg, func(state *State) error {
		state.Subscriptions[kept.ID] = &kept
		delete(state.Refused, want.Owner)
		return nil
	})
	g.tell(Told{Kind: ToldSubscribed, Outcome: Feature(want.Owner), Count: 1})
	kept.Secret = ""
	return kept, err
}

// Extends the subscription until the time given, or as long as Graph lets its resource last, which signs it in again too. A subscription
// whose resource data is encrypted for a certificate older than the newest is handed the newest
func (g *Graph) Renew(ctx context.Context, cfg *config.Config, id string, to time.Time) (Subscription, error) {
	client, err := g.Client(cfg)
	if err != nil {
		return Subscription{}, err
	}
	state, err := load(cfg)
	if err != nil {
		return Subscription{}, err
	}
	kept := state.Subscriptions[id]
	if to.IsZero() {
		resource, data := "", false
		if kept != nil {
			resource, data = kept.Resource, kept.Data
		}
		to = graph.Until(resource, data, time.Now())
	}
	body := map[string]any{"expirationDateTime": to.UTC().Format(time.RFC3339)}
	certificate := ""
	if kept != nil && kept.Data {
		if n := len(state.Certificates); n > 0 && state.Certificates[n-1].ID != kept.Certificate {
			newest := state.Certificates[n-1]
			body["encryptionCertificate"], body["encryptionCertificateId"], certificate = newest.Encoded(), newest.ID, newest.ID
		}
	}
	var renewed remote
	if err := client.Send(ctx, http.MethodPatch, "/subscriptions/"+url.PathEscape(id), body, &renewed); err != nil {
		g.tell(Told{Kind: ToldFailed, Outcome: "renew", Count: 1})
		return Subscription{}, err
	}
	ends := cmp.Or(renewed.Expires, to)
	out := Subscription{ID: id, Resource: renewed.Resource, Change: renewed.Change, Address: renewed.Address, Expires: ends, Status: Active,
		Renewed: time.Now().UTC()}
	err = update(ctx, cfg, func(state *State) error {
		if s := state.Subscriptions[id]; s != nil {
			s.Expires, s.Status, s.Renewed = ends, Active, time.Now().UTC()
			if certificate != "" {
				s.Certificate = certificate
			}
			out = *s
		}
		return nil
	})
	g.tell(Told{Kind: ToldRenewed, Outcome: Feature(out.Owner), Count: 1})
	out.Secret = ""
	return out, err
}

// Signs the subscription in again as Graph asks before its token runs out, by a renewal, which does that too. Nothing when it was renewed
// within the ten minutes Graph asks to keep the two apart
func (g *Graph) Reauthorize(ctx context.Context, cfg *config.Config, id string) error {
	state, err := load(cfg)
	if err != nil {
		return err
	}
	if kept := state.Subscriptions[id]; kept != nil && time.Since(kept.Renewed) < reauthorizeGap {
		return nil
	}
	_, err = g.Renew(ctx, cfg, id, time.Time{})
	return err
}

// Deletes the subscription at Graph and forgets it. One Graph no longer has is only forgotten. A feature that still wants it has it made
// again at the next look
func (g *Graph) Remove(ctx context.Context, cfg *config.Config, id string) error {
	client, err := g.Client(cfg)
	if err != nil {
		return err
	}
	if err := client.Send(ctx, http.MethodDelete, "/subscriptions/"+url.PathEscape(id), nil, nil); err != nil &&
		StatusOf(err) != http.StatusNotFound {
		return err
	}
	g.tell(Told{Kind: ToldRemoved, Count: 1})
	if err := g.forget(ctx, cfg, id); err != nil {
		return fmt.Errorf("Microsoft deleted the subscription, but the local record could not be removed: %w", err)
	}
	return nil
}

// Forgets a subscription kept
func (g *Graph) forget(ctx context.Context, cfg *config.Config, id string) error {
	return update(ctx, cfg, func(state *State) error {
		delete(state.Subscriptions, id)
		return nil
	})
}

// prune deletes the certificates that subscriptions do not use, but always keeps the newest certificate
func (g *Graph) prune(ctx context.Context, cfg *config.Config) error {
	return update(ctx, cfg, func(state *State) error {
		named := map[string]bool{}
		for _, s := range state.Subscriptions {
			named[s.Certificate] = true
		}
		var kept []graph.Certificate
		for i, cert := range state.Certificates {
			if named[cert.ID] || i == len(state.Certificates)-1 {
				kept = append(kept, cert)
			}
		}
		state.Certificates = kept
		return nil
	})
}

// A subscription Graph has of the app, and whether the profile keeps it
type Listed struct {
	Subscription
	Ours bool
}

// Every subscription Graph has of the app, those the profile keeps or that carry its secret marked
func (g *Graph) Subscriptions(ctx context.Context, cfg *config.Config) ([]Listed, error) {
	client, err := g.Client(cfg)
	if err != nil {
		return nil, err
	}
	listed, err := client.Collect(ctx, "/subscriptions", nil)
	if err != nil {
		return nil, err
	}
	state, err := load(cfg)
	if err != nil {
		return nil, err
	}
	fixed := strings.TrimSpace(cfg.GetString(msgraphconfig.ClientState))
	var out []Listed
	for _, raw := range listed {
		var r remote
		if json.Unmarshal(raw, &r) != nil || r.ID == "" {
			continue
		}
		status := Active
		if !r.Expires.After(time.Now()) {
			status = Expired
		}
		item := Listed{Subscription: Subscription{ID: r.ID, Resource: r.Resource, Change: r.Change, Data: r.Data, Address: r.Address,
			Lifecycle: r.Lifecycle, Expires: r.Expires, Status: status}}
		if kept := state.Subscriptions[r.ID]; kept != nil {
			item.Owner, item.Title, item.Made, item.Renewed, item.LastNotice = kept.Owner, kept.Title, kept.Made, kept.Renewed, kept.LastNotice
			item.Ours = true
		} else if fixed != "" && r.State == fixed {
			item.Ours = true
		}
		out = append(out, item)
	}
	return out, nil
}
