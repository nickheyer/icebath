package profile

import (
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Name of the account the container image of icebath runs as, whose home is the data volume
const imageAccount = "icebath"

// Folder of the defaults the container image of icebath carries, laid out as the data volume is, which go into a volume that never had them
const imageDefaults = "/opt/icebath/defaults"

// Variables that give the account of the image the ids it takes, each before the name NAS images use for it
var (
	uidVariables = []string{"ICEBATH_UID", "PUID"}
	gidVariables = []string{"ICEBATH_GID", "PGID"}
)

// Least and most id the account of the image takes
const (
	leastID = 1
	mostID  = 65534
)

// What a process found as it started from the container image of icebath, and what its start made of the container
type Boot struct {
	// It runs from the container image, as the image's marker says of its program; nothing else holds outside the image
	Marked bool
	// It started as root, and stays root as server.StayRoot asks
	Root, Stays bool
	// It prepares the container for the account: the first process of the container, or a server
	Prepares bool
	// The account of the image as the start left it, its runtime folder among it once handed; zero when the image has none
	Account server.Account
	// Ids the variables asked the account to take, zero for one not asked
	UID, GID int
	// Folder of the defaults the image carries
	Defaults string
	// When it started, and the start of the first process of the container, which tells the start of this container from that of an
	// earlier one
	At    time.Time
	First string
	// What the start did, each a sentence a person reads, and what went wrong
	Done     []string
	Problems []Problem
	// Ids the account had before the start changed them
	before server.Account
}

// What went wrong as a process started in the image, under a name that stays the same from one start to the next
type Problem struct {
	Key string
	// Whole sentences a person reads
	Text string
}

// Notes what the start did, said in the log too
func (b *Boot) did(text string) {
	b.Done = append(b.Done, text)
	log.Info().Msg(text)
}

// Notes what went wrong under the key, the text said in the log too
func (b *Boot) problem(key, text string) {
	b.Problems = append(b.Problems, Problem{Key: key, Text: text})
	log.Warn().Msg(text)
}

// Whether this process runs from the container image of icebath: its marker is there and describes this program, or does not read, which
// still marks the image
func imaged() bool {
	marker, marked, err := install.Marker()
	if !marked {
		return false
	}
	if err != nil {
		return true
	}
	exe, _ := os.Executable()
	return marker.Describes(fsx.Resolved(exe))
}

// What the start of this process found of the container image and made of it, the zero Boot outside the image
func (p *Profiles) Boot() Boot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.boot
}
