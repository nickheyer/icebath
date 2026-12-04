package cli

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Has the help of every command, its flags and the groups of the root said in the language: under the structural name cli:<path>:short,
// cli:<path>:long, cli:<path>:flag.<name> and cli:group.<id>:title, otherwise by its English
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
