package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	bitwardenserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	bitwardenv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is how /bitwarden is called.
const usage = "[@profile] [status | projects | setup <project> [us | eu | <server URL>] | token]"

// guide is what /bitwarden help answers.
const guide = "**/bitwarden**: Bitwarden Secrets Manager, which loads every secret of one project into the profile through bws.\n" +
	"\n" +
	"  `/bitwarden`, `status`                       The settings, the bws program and whether the saved access token works\n" +
	"  `projects`                                   The projects the saved access token sees on the saved server\n" +
	"  `setup <project> [us|eu|server URL]`         Load a project, by its name or its ID, with the saved access token, and turn " +
	"Bitwarden on for it and the server\n" +
	"\n" +
	"Start with @profile to act on another profile. Turn Bitwarden on and off, see what it loaded, and load it again with /secrets. An " +
	"access token is never typed in chat: save one from your icebath client. " + bitwardenconfig.TokenHelp

// tokenless is what /bitwarden token answers, since an access token is never typed in chat.
const tokenless = "An access token is never typed in chat. Save or replace it from your icebath client. " + bitwardenconfig.TokenHelp

type commands struct {
	verbs *bitwardenserver.Verbs
}

// Register adds /bitwarden to registry. verbs are what BitwardenService does.
func Register(registry *slash.Registry, verbs *bitwardenserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{
		Name:        bitwardenconfig.Name,
		Usage:       usage,
		Help:        "Set up Bitwarden Secrets Manager and check its token",
		Run:         c.run,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		// Setting Bitwarden up changes the secrets loaded into the profile, which BitwardenService holds to CanLower.
		Who: []slash.Who{{Verbs: []string{"setup"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "changes the secrets loaded into this profile"}},
	}})
}

// run answers /bitwarden for the profile an "@profile" prefix names, or the caller's: bare and with status with the Bitwarden state,
// and after a verb with what the verb did.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong(bitwardenconfig.Name, usage, strs.Sentence(err.Error())))
	}
	verb := "status"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	if slash.Helping(verb) || slash.Asked(words, 0) {
		return guide, nil
	}
	given, err := slash.Parse(bitwardenconfig.Name, verb, usage, slash.Options{}, rest, words)
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(c.verb(ctx, cfg, verb, given))
}

// verb does what verb says with the words given after it. Who may set Bitwarden up is the command's rule (Who).
func (c commands) verb(ctx context.Context, cfg *config.Config, verb string, given slash.Given) (string, error) {
	switch verb {
	case "status":
		if len(given.Words) > 0 {
			return "", given.Wrong("/bitwarden status takes nothing after it.")
		}
		return c.status(ctx, cfg)
	case "projects":
		if len(given.Words) > 0 {
			return "", given.Wrong("/bitwarden projects takes nothing after it.")
		}
		return c.projects(ctx, cfg)
	case "setup":
		if len(given.Words) == 0 || len(given.Words) > 2 {
			return "", given.Wrong("Give the project, by its name or its ID, and then us, eu or the URL of your server when it is not the " +
				"saved one.")
		}
		return c.setup(ctx, cfg, given.Words)
	case "token":
		return "", errors.New(tokenless)
	}
	return "", given.Wrong("/bitwarden has no " + strs.Typed(verb) + ". Send /bitwarden help for what it does.")
}

// status says the Bitwarden settings of cfg's profile, the bws program and whether the saved access token works.
func (c commands) status(ctx context.Context, cfg *config.Config) (string, error) {
	state, err := c.verbs.State(ctx, &bitwardenv1.StateRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", err
	}
	checked, err := c.verbs.Validate(ctx, &bitwardenv1.ValidateRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", err
	}
	on := "Off"
	if state.GetEnabled() {
		on = "On"
	}
	set := "not set"
	if state.GetTokenSet() {
		set = "set"
	}
	lines := []string{"**Bitwarden Secrets Manager**: " + on, "- Token: " + state.GetTokenEnv() + ", " + set}
	switch {
	case checked.GetSkipped() != "":
		lines = append(lines, "- Token check: not run. "+strs.Full(checked.GetSkipped()))
	case checked.GetPassed():
		lines = append(lines, "- Token check: Bitwarden accepts it")
	default:
		lines = append(lines, "- Token check: refused. "+said(checked.GetFailure()))
	}
	if checked.GetOddToken() {
		lines = append(lines, "- Warning: the token does not start with 0., so it may not be a Secrets Manager access token")
	}
	lines = append(lines, "- Project: "+strs.Filled(state.GetProjectId(), "None"), "- Server: "+reached(state),
		"- Region: "+bitwardensecrets.TitleOf(state.GetRegion()))
	program := "Not installed"
	if state.GetBinary() != "" {
		program = state.GetBinary() + ", " + state.GetVersion()
	}
	lines = append(lines, "- Program: "+program, "- Keys file: "+state.GetEnvPath())
	switch {
	case !state.GetTokenSet():
		lines = append(lines, "Save an access token from your icebath client, then set Bitwarden up with /bitwarden setup <project>.")
	case state.GetProjectId() == "":
		lines = append(lines, "Choose a project with /bitwarden projects, then set Bitwarden up with /bitwarden setup <project>.")
	case !state.GetEnabled():
		lines = append(lines, "Turn it on with /secrets on "+bitwardenconfig.Name+".")
	}
	return strings.Join(lines, "\n"), nil
}

// reached says the server bws reaches: the one in settings, else the profile's BWS_SERVER_URL, else the US cloud.
func reached(state *bitwardenv1.StateResponse) string {
	switch {
	case state.GetServerUrl() != "":
		return state.GetServerUrl()
	case state.GetEnvServerUrl() != "":
		return state.GetEnvServerUrl() + " from " + bitwardenconfig.ServerURLEnv
	}
	return bitwardensecrets.USServer
}

// said says why Bitwarden refused and what to do about it.
func said(failure *bitwardenv1.Failure) string {
	return strings.TrimSpace(strs.Full(failure.GetText()) + " " + failure.GetRemedy())
}

// projects says the projects the saved access token sees on the saved server of cfg's profile.
func (c commands) projects(ctx context.Context, cfg *config.Config) (string, error) {
	listed, err := c.list(ctx, cfg)
	if err != nil {
		return "", err
	}
	if failure := listed.GetFailure(); failure != nil {
		return "", errors.New(said(failure))
	}
	if len(listed.GetProjects()) == 0 {
		return listed.GetRemedy(), nil
	}
	lines := []string{"Projects the access token sees:"}
	for _, project := range listed.GetProjects() {
		lines = append(lines, "- "+project.GetName()+" ("+project.GetId()+")")
	}
	return strings.Join(append(lines, "Set Bitwarden up for one with /bitwarden setup <project>."), "\n"), nil
}

// list lists the projects the saved access token sees on the saved server, as written so a ${NAME} reference is expanded by Projects.
func (c commands) list(ctx context.Context, cfg *config.Config) (*bitwardenv1.ProjectsResponse, error) {
	state, err := c.verbs.State(ctx, &bitwardenv1.StateRequest{Profile: cfg.Profile()})
	if err != nil {
		return nil, err
	}
	return c.verbs.Projects(ctx, &bitwardenv1.ProjectsRequest{Profile: cfg.Profile(), ServerUrl: state.GetServerUrl()})
}

// setup sets Bitwarden up with the saved access token for the project words name, by its name or its ID, on the server the second
// word names (us, eu or a URL) or the saved server, and says what the next load does with each secret.
func (c commands) setup(ctx context.Context, cfg *config.Config, words []string) (string, error) {
	state, err := c.verbs.State(ctx, &bitwardenv1.StateRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", err
	}
	target := state.GetServerUrl()
	if len(words) == 2 {
		target = words[1]
		for _, region := range bitwardensecrets.Regions() {
			if strings.EqualFold(words[1], region.ID) && region.ID != bitwardensecrets.Own {
				target = region.URL
			}
		}
	}
	project := words[0]
	if listed, err := c.verbs.Projects(ctx, &bitwardenv1.ProjectsRequest{Profile: cfg.Profile(), ServerUrl: target}); err == nil {
		for _, each := range listed.GetProjects() {
			if strings.EqualFold(each.GetName(), project) {
				project = each.GetId()
			}
		}
	}
	preview, err := c.verbs.Setup(ctx, &bitwardenv1.SetupRequest{Profile: cfg.Profile(), ProjectId: project, ServerUrl: target})
	if err != nil {
		return "", err
	}
	lines := []string{"Bitwarden is on and loads project " + words[0] + ". What it does with each secret on every start:"}
	if len(preview.GetRows()) == 0 {
		lines = []string{"Bitwarden is on and loads project " + words[0] + ", which holds no secret yet."}
	}
	for _, row := range preview.GetRows() {
		lines = append(lines, "- "+row.GetName()+": "+row.GetSaid())
	}
	for _, warning := range preview.GetWarnings() {
		lines = append(lines, "Warning: "+strs.Full(warning))
	}
	return strings.Join(lines, "\n"), nil
}
