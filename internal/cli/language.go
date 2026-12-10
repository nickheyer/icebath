package cli

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// spoken localizes command help, flags, and group titles using keys cli:<path>:short, cli:<path>:long,
// cli:<path>:flag.<name>, and cli:group.<id>:title.
func spoken(root *cobra.Command, l *lang.Language) {
	for _, group := range root.Groups() {
		group.Title = l.Copy("cli:group."+group.ID+":title", group.Title)
	}
	var walk func(command *cobra.Command)
	walk = func(command *cobra.Command) {
		path := strings.TrimSpace(strings.TrimPrefix(command.CommandPath(), root.Name()))
		if path == "" {
			path = root.Name()
		}
		command.Short = l.Copy("cli:"+path+":short", command.Short)
		command.Long = l.Copy("cli:"+path+":long", command.Long)
		command.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			flag.Usage = l.Copy("cli:"+path+":flag."+flag.Name, flag.Usage)
		})
		for _, child := range command.Commands() {
			walk(child)
		}
	}
	walk(root)
}
