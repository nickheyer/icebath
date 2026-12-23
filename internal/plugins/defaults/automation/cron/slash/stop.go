package slash

import (
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// stop stops the in-flight runs of the job named first in rest, giving the rest of the words as the reason.
func (c commands) stop(cfg *config.Config, rest string) (string, error) {
	ref, why, _ := strings.Cut(strings.TrimSpace(rest), " ")
	if ref == "" {
		return "", errors.New("Usage: /cron stop <job> [<reason>]. Run /cron list to see jobs.")
	}
	stopped, err := c.scheduler.Stop(cfg, ref, why)
	if err != nil {
		return "", err
	}
	return stopped.Message(), nil
}
