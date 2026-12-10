package app

import (
	"cmp"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// previewWords formats a schedule preview string with its meaning, next three runs, and any note.
func previewWords(p *cronv1.PreviewResponse) string {
	words := []string{cmp.Or(p.GetMeaning(), "Runs "+p.GetDisplay()+"."), runsWords(p.GetNext())}
	if p.GetNote() != "" {
		words = append(words, p.GetNote())
	}
	return strings.Join(words, " ")
}

// runsWords formats the next three scheduled timestamps as a sentence.
func runsWords(next []*timestamppb.Timestamp) string {
	if len(next) == 0 {
		return "No upcoming runs."
	}
	at := make([]string, 0, 3)
	for _, n := range next[:min(3, len(next))] {
		at = append(at, n.AsTime().Local().Format("Mon 2 Jan 15:04"))
	}
	return "Next: " + strs.And(at) + "."
}
