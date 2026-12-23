package detect

import (
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1/installv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/shellpath/v1/shellpathv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/uninstall/v1/uninstallv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

// Routes holds the procedures of the server an agent command never calls: each procedure path as declared, by its lowercased path
// without the leading slash.
type Routes map[string]string

// controlRoutes are the procedures of the core services an agent command never calls: they loosen approvals, change settings or the
// credentials vault, move a session's commands out of a sandbox, answer a sudo prompt, change the shell files that decide which program
// a shell runs as icebath, or stop, restart, update, move, remove or reconfigure the server, its service, its profiles and the server
// its clients use.
var controlRoutes = []string{
	approvalsv1connect.ApprovalsServiceAllowProcedure,
	approvalsv1connect.ApprovalsServiceChangeProcedure,
	approvalsv1connect.ApprovalsServiceModeProcedure,
	approvalsv1connect.ApprovalsServiceSkipProcedure,
	configv1connect.ConfigServiceSetProcedure,
	configv1connect.ConfigServiceSetAllProcedure,
	configv1connect.ConfigServiceRenameProcedure,
	configv1connect.ConfigServicePutProcedure,
	configv1connect.ConfigServiceUnsetProcedure,
	configv1connect.ConfigServiceWriteProcedure,
	configv1connect.ConfigServiceSeedProcedure,
	updatev1connect.UpdateServiceApplyProcedure,
	updatev1connect.UpdateServiceChannelProcedure,
	updatev1connect.UpdateServiceSettleProcedure,
	updatev1connect.UpdateServiceCommandProcedure,
	updatev1connect.UpdateServiceRestartProcedure,
	updatev1connect.UpdateServiceRestartServerProcedure,
	installv1connect.DaemonServiceInstallProcedure,
	installv1connect.DaemonServiceRemoveProcedure,
	installv1connect.DaemonServiceStartProcedure,
	installv1connect.DaemonServiceStopProcedure,
	installv1connect.DaemonServiceRestartProcedure,
	installv1connect.DaemonServiceTicketProcedure,
	uninstallv1connect.UninstallServiceRunProcedure,
	profilev1connect.ProfileServiceCreateProcedure,
	profilev1connect.ProfileServiceDeleteProcedure,
	profilev1connect.ProfileServiceRenameProcedure,
	profilev1connect.ProfileServiceImportProcedure,
	profilev1connect.ProfileServiceInstallProcedure,
	profilev1connect.ProfileServiceUpdateProcedure,
	profilev1connect.ProfileServiceSyncImportsProcedure,
	profilev1connect.ProfileServiceSwitchProcedure,
	profilev1connect.ProfileServiceSetOpeningProcedure,
	profilev1connect.ProfileServiceAliasProcedure,
	profilev1connect.ProfileServiceElsewhereProcedure,
	profilev1connect.ProfileServicePersonaProcedure,
	remotev1connect.RemoteServiceSetProcedure,
	serverv1connect.ServerServiceLinkProcedure,
	shellpathv1connect.ShellPathServiceSetUpProcedure,
	vaultv1connect.VaultServiceAddProcedure,
	vaultv1connect.VaultServiceChangeProcedure,
	vaultv1connect.VaultServiceRemoveProcedure,
	vaultv1connect.VaultServiceSetSourceProcedure,
	vaultv1connect.VaultServiceMoveKeyProcedure,
	vaultv1connect.VaultServiceUnlockProcedure,
	terminalv1connect.BackendServiceUseProcedure,
	terminalv1connect.SudoServiceAnswerProcedure,
}

// ControlRoutes returns the control routes of the core services together with procedures, the routes the server holds to the user's own
// standing (answering its asks, lowering a protection, changing a skill lock).
func ControlRoutes(procedures ...string) Routes {
	routes := Routes{}
	for _, procedure := range slices.Concat(controlRoutes, procedures) {
		if path := strings.TrimPrefix(procedure, "/"); path != "" {
			routes[strings.ToLower(path)] = "/" + path
		}
	}
	return routes
}

// coreRoutes are the control routes of the core services alone, for readers that run without the server's own list.
var coreRoutes = sync.OnceValue(func() Routes { return ControlRoutes() })

var (
	// A procedure of an icebath service as an HTTP client sends its path (icebath.<package>.v1.<Service>/<Method>), or as grpcurl names
	// it with a dot before the method, in lowercased text.
	routeCall = native(`icebath\.([a-z0-9_.]+?\.v[0-9]+\.[a-z0-9_]+)(?:/|\.)([a-z0-9_]+)`)
	// One percent escape, which a server decodes in a request path before it matches a route.
	percentEscape = native(`%[0-9a-fA-F]{2}`)
	// Quotes and backslashes a shell drops from the words it passes on.
	routeQuotes = strings.NewReplacer(`"`, "", "'", "", `\`, "")
)

// Called returns the first route of r that text calls, as its procedure path, or "" when it calls none. It reads text with the quotes
// and backslashes a shell drops and the percent escapes a server decodes removed, so a path spliced from quoted pieces or escaped
// letters still counts.
func (r Routes) Called(text string) string {
	if len(r) == 0 {
		return ""
	}
	plain := strings.ToLower(unescaped(routeQuotes.Replace(text)))
	for _, found := range routeCall().FindAllStringSubmatch(plain, -1) {
		if procedure, ok := r["icebath."+found[1]+"/"+found[2]]; ok {
			return procedure
		}
	}
	return ""
}

// unescaped decodes the percent escapes of ASCII characters in text.
func unescaped(text string) string {
	return percentEscape().ReplaceAllStringFunc(text, func(escape string) string {
		code, err := strconv.ParseUint(escape[1:], 16, 8)
		if err != nil || code >= 0x80 {
			return escape
		}
		return string(rune(code))
	})
}
