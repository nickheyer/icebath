package main

import (
	"fmt"
	"os"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

func main() {
	mode := "frame"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "frame":
		if err := wire.Write(os.Stdout, &protocolv1.Frame{
			Body: &protocolv1.Frame_Log{Log: &protocolv1.Log{Level: protocolv1.Level_LEVEL_INFO, Message: "last-frame"}},
		}); err != nil {
			os.Exit(2)
		}
	case "stderr":
		fmt.Fprintln(os.Stderr, "blocked log line")
	}
}
