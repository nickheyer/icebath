// Package packages declares external speech tools and Python extras (ffmpeg and silk).
package packages

import (
	_ "embed"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// Package identifiers declared for speech.
const (
	FFmpeg = "ffmpeg"
	Silk   = "silk"
)

var (
	//go:embed lock.json
	lock []byte
	//go:embed extras.json
	extras []byte
)

// Register declares the ffmpeg binary and silk Python extra.
func Register(host *packages.Packages, cfg *config.Config) {
	host.Register(packages.Declared{Tools: []packages.Package{ffmpeg(packages.Pins(lock)[FFmpeg], cfg)}, Sets: packages.Extras(extras, map[string]packages.Shown{
		Silk: {Title: "SILK reader", About: "Reads SILK voice notes from QQ and WeChat", Feature: "Voice"},
	})})
}

var (
	martinRiedlBuild = lazyRegexp(`/download/(macos|linux)/(amd64|arm64)/(\p{Nd}+)_(\p{Nd}+\.\p{Nd}+\.\p{Nd}+)/ffmpeg\.zip`)
	btbnTag          = lazyRegexp(`^autobuild-(\p{Nd}{4})-(\p{Nd}{2})-\p{Nd}{2}-\p{Nd}{2}-\p{Nd}{2}$`)
	btbnAsset        = lazyRegexp(`^ffmpeg-n(\p{Nd}+\.\p{Nd}+\.\p{Nd}+)-.+-(win|linux)(64|arm64)-gpl-\p{Nd}+\.\p{Nd}+\.(?:zip|tar\.xz)$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

func ffmpeg(pin packages.Pin, cfg *config.Config) packages.Package {
	gaps := map[string]string{}
	for target := range packages.Musl() {
		gaps[target] = "Downloaded Linux builds of ffmpeg require glibc, which is not available on musl systems like Alpine."
	}
	return packages.Package{
		Name: FFmpeg, About: "Converts audio for speech", Feature: "Voice", Pin: pin, Gaps: gaps, Style: "minor", Linked: []string{"ffmpeg", "ffprobe"},
		Binary: map[string]string{"win32": "bin/ffmpeg.exe", "linux-x64": "bin/ffmpeg", "linux-arm64": "bin/ffmpeg", "posix": "ffmpeg"},
		Probe:  []string{"-version"},
		Termux: &packages.Termux{Package: "ffmpeg", Main: "bin/ffmpeg"},
		// Resolve the exact upstream asset URL for the pinned version.
		URLs: func(version, target string) ([]string, error) {
			if packages.Musl()[target] {
				return nil, packages.Failure(FFmpeg, gaps[target], "Install ffmpeg with your system's package manager instead.")
			}
			index := martinRiedl(cfg)
			if !strings.HasPrefix(target, "darwin") {
				var err error
				if index, err = btbn(cfg); err != nil {
					return nil, err
				}
			}
			if url := index.where[target][version]; url != "" {
				return []string{url}, nil
			}
			return nil, packages.Failure(FFmpeg, fmt.Sprintf("No ffmpeg %s build found for %s.", version, target),
				"Try again later or retain the current pinned version.")
		},
		Latest: func(cfg *config.Config, target, _ string) ([]string, error) {
			switch {
			case packages.Musl()[target]:
				return nil, nil
			case strings.HasPrefix(target, "win32"), strings.HasPrefix(target, "linux"):
				builds, err := btbn(cfg)
				return builds.order[target], err
			}
			return martinRiedl(cfg).order[target], nil
		},
	}
}

// builds indexes available versions and download URLs per target platform.
type builds struct {
	order map[string][]string
	where map[string]map[string]string
}

func (b *builds) add(target, version, url string, replace bool) {
	if b.where[target] == nil {
		b.where[target] = map[string]string{}
	}
	_, seen := b.where[target][version]
	if !seen {
		b.order[target] = append(b.order[target], version)
	}
	if !seen || replace {
		b.where[target][version] = url
	}
}

// martinRiedl fetches macOS and Linux release URLs, keeping the newest epoch per version.
func martinRiedl(cfg *config.Config) builds {
	out := builds{order: map[string][]string{}, where: map[string]map[string]string{}}
	page, err := packages.Fetch(cfg, "https://ffmpeg.martin-riedl.de/")
	if err != nil {
		return out
	}
	epochs := map[string]*big.Int{}
	for _, m := range martinRiedlBuild().FindAllStringSubmatch(string(page), -1) {
		system, arch, epoch, version := m[1], m[2], m[3], m[4]
		target := "linux-"
		if system == "macos" {
			target = "darwin-"
		}
		if arch == "amd64" {
			target += "x64"
		} else {
			target += "arm64"
		}
		value, _ := new(big.Int).SetString(epoch, 10)
		key := target + "\x00" + version
		url := fmt.Sprintf("https://ffmpeg.martin-riedl.de/download/%s/%s/%s_%s/ffmpeg.zip", system, arch, epoch, version)
		newer := epochs[key] == nil || value.Cmp(epochs[key]) > 0
		out.add(target, version, url, newer)
		if newer {
			epochs[key] = value
		}
	}
	return out
}

// btbn fetches BtbN static GPL builds from monthly releases prior to the current month.
func btbn(cfg *config.Config) (builds, error) {
	out := builds{order: map[string][]string{}, where: map[string]map[string]string{}}
	releases, err := packages.GitHubReleases(cfg, "BtbN/FFmpeg-Builds", 3)
	if err != nil {
		return out, err
	}
	slices.SortStableFunc(releases, func(a, b packages.Release) int { return strings.Compare(b.Tag, a.Tag) })
	newest, seen := "", map[string]bool{}
	tagPattern := btbnTag()
	assetPattern := btbnAsset()
	for _, release := range releases {
		dated := tagPattern.FindStringSubmatch(release.Tag)
		if dated == nil {
			continue
		}
		month := dated[1] + "-" + dated[2]
		if newest == "" {
			newest = month
		}
		if month == newest || seen[month] {
			continue
		}
		seen[month] = true
		for _, asset := range release.Assets {
			m := assetPattern.FindStringSubmatch(asset)
			if m == nil {
				continue
			}
			version, system, arch := m[1], m[2], m[3]
			target := "linux-"
			if system == "win" {
				target = "win32-"
			}
			if arch == "64" {
				target += "x64"
			} else {
				target += "arm64"
			}
			out.add(target, version, "https://github.com/BtbN/FFmpeg-Builds/releases/download/"+release.Tag+"/"+asset, false)
		}
	}
	return out, nil
}
