// Package server serves non-config terminal app data: profile styles and their edits, and the tips catalog.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	appv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/app/v1/appv1connect"
)

// Profile subdirectory containing custom YAML style files.
const stylesFolder = "styles"

// etagDigits is how many hex digits of the skins' SHA-256 the content tag keeps.
const etagDigits = 16

type service struct {
	config *config.Config
	// verbs lists and edits styles, for this service and the /style command alike.
	verbs *Verbs
	// slash holds the commands a tip may name. A tip is given to a caller that is offered every command it names.
	slash *slash.Slash
	// host knows what each window declared about its client.
	host *server.Server
}

// Register adds the app service and returns its style verbs for the /style command. ext lists the styles enabled extensions bundle,
// and commands are the slash commands the startup tips are matched against.
func Register(host *server.Server, cfg *config.Config, ext *extensions.Extensions, commands *slash.Slash) *Verbs {
	verbs := &Verbs{extensions: ext}
	host.Register(&service{config: cfg, verbs: verbs, slash: commands, host: host})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	appv1connect.RegisterAppServiceHandler(services, s)
}

// Skins returns all YAML style files from the profile's styles directory with their content tag.
func (s *service) Skins(ctx context.Context, request *appv1.SkinsRequest) (*appv1.SkinsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	skins := skinsOf(cfg)
	return &appv1.SkinsResponse{Skins: skins, Etag: etag(skins)}, nil
}

// Greeting names the skins part of a hello answer.
func (s *service) Greeting() string { return "skins" }

// Greet answers a connecting client with the content tag of its profile's skins and none of the files, so a client that already
// holds an unchanged set skips downloading it again.
func (s *service) Greet(ctx context.Context, hello server.Hello) (proto.Message, error) {
	cfg, err := server.Profile(ctx, s.config, hello.Profile)
	if err != nil {
		return nil, err
	}
	return &appv1.SkinsResponse{Etag: etag(skinsOf(cfg))}, nil
}

// skinsOf reads the profile's YAML style files in name order, skipping any file that cannot be read.
func skinsOf(cfg *config.Config) []*appv1.Skin {
	files, _ := filepath.Glob(filepath.Join(cfg.ProfileDir(cfg.Profile()), stylesFolder, "*.yaml"))
	var skins []*appv1.Skin
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil {
			skins = append(skins, &appv1.Skin{Name: strings.TrimSuffix(filepath.Base(file), ".yaml"), Data: data})
		}
	}
	return skins
}

// etag returns the content tag of skins: the first etagDigits hex digits of a SHA-256 over each skin's name and contents, each part
// framed by its length so no name runs into the next contents. It is empty when there are no skins.
func etag(skins []*appv1.Skin) string {
	if len(skins) == 0 {
		return ""
	}
	sum := sha256.New()
	var frame []byte
	for _, skin := range skins {
		frame = binary.BigEndian.AppendUint64(frame[:0], uint64(len(skin.GetName())))
		frame = append(frame, skin.GetName()...)
		frame = binary.BigEndian.AppendUint64(frame, uint64(len(skin.GetData())))
		sum.Write(frame)
		sum.Write(skin.GetData())
	}
	return hex.EncodeToString(sum.Sum(nil))[:etagDigits]
}
