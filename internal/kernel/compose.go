package kernel

import (
	"context"
	"errors"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	acpdoctor "github.com/lotekrelay/icebath/v2/internal/acp/doctor"
	acpserver "github.com/lotekrelay/icebath/v2/internal/acp/server"
	acpstatus "github.com/lotekrelay/icebath/v2/internal/acp/status"
	"github.com/lotekrelay/icebath/v2/internal/api"
	apibackup "github.com/lotekrelay/icebath/v2/internal/api/backup"
	apisecurity "github.com/lotekrelay/icebath/v2/internal/api/security"
	apiserver "github.com/lotekrelay/icebath/v2/internal/api/server"
	apistatus "github.com/lotekrelay/icebath/v2/internal/api/status"
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsdoctor "github.com/lotekrelay/icebath/v2/internal/approvals/doctor"
	approvalsmigrate "github.com/lotekrelay/icebath/v2/internal/approvals/migrate"
	approvalsmonitoring "github.com/lotekrelay/icebath/v2/internal/approvals/monitoring"
	approvalssecurity "github.com/lotekrelay/icebath/v2/internal/approvals/security"
	approvalsserver "github.com/lotekrelay/icebath/v2/internal/approvals/server"
	approvalsstatus "github.com/lotekrelay/icebath/v2/internal/approvals/status"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliarydoctor "github.com/lotekrelay/icebath/v2/internal/auxiliary/doctor"
	auxiliaryextensions "github.com/lotekrelay/icebath/v2/internal/auxiliary/extensions"
	auxiliarymonitoring "github.com/lotekrelay/icebath/v2/internal/auxiliary/monitoring"
	auxiliarysetup "github.com/lotekrelay/icebath/v2/internal/auxiliary/setup"
	auxiliarystatus "github.com/lotekrelay/icebath/v2/internal/auxiliary/status"
	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupdoctor "github.com/lotekrelay/icebath/v2/internal/backup/doctor"
	backupmonitoring "github.com/lotekrelay/icebath/v2/internal/backup/monitoring"
	backuprunner "github.com/lotekrelay/icebath/v2/internal/backup/runner"
	backupsecurity "github.com/lotekrelay/icebath/v2/internal/backup/security"
	backupserver "github.com/lotekrelay/icebath/v2/internal/backup/server"
	backupslash "github.com/lotekrelay/icebath/v2/internal/backup/slash"
	backupstatus "github.com/lotekrelay/icebath/v2/internal/backup/status"
	backupuninstall "github.com/lotekrelay/icebath/v2/internal/backup/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	botdesktopbackup "github.com/lotekrelay/icebath/v2/internal/botdesktop/backup"
	botdesktopdoctor "github.com/lotekrelay/icebath/v2/internal/botdesktop/doctor"
	botdesktopmonitoring "github.com/lotekrelay/icebath/v2/internal/botdesktop/monitoring"
	botdesktopserver "github.com/lotekrelay/icebath/v2/internal/botdesktop/server"
	botdesktopslash "github.com/lotekrelay/icebath/v2/internal/botdesktop/slash"
	botdesktopstatus "github.com/lotekrelay/icebath/v2/internal/botdesktop/status"
	botdesktopuninstall "github.com/lotekrelay/icebath/v2/internal/botdesktop/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserdoctor "github.com/lotekrelay/icebath/v2/internal/browser/doctor"
	browsersecurity "github.com/lotekrelay/icebath/v2/internal/browser/security"
	browserstatus "github.com/lotekrelay/icebath/v2/internal/browser/status"
	checkpointsbackup "github.com/lotekrelay/icebath/v2/internal/checkpoints/backup"
	checkpointsdoctor "github.com/lotekrelay/icebath/v2/internal/checkpoints/doctor"
	checkpointssetup "github.com/lotekrelay/icebath/v2/internal/checkpoints/setup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	configbackup "github.com/lotekrelay/icebath/v2/internal/config/backup"
	configdoctor "github.com/lotekrelay/icebath/v2/internal/config/doctor"
	configmigrate "github.com/lotekrelay/icebath/v2/internal/config/migrate"
	configsecurity "github.com/lotekrelay/icebath/v2/internal/config/security"
	configserver "github.com/lotekrelay/icebath/v2/internal/config/server"
	configslash "github.com/lotekrelay/icebath/v2/internal/config/slash"
	configstatus "github.com/lotekrelay/icebath/v2/internal/config/status"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsrunner "github.com/lotekrelay/icebath/v2/internal/contexts/runner"
	contextssetup "github.com/lotekrelay/icebath/v2/internal/contexts/setup"
	contextsstatus "github.com/lotekrelay/icebath/v2/internal/contexts/status"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	credentialsconfig "github.com/lotekrelay/icebath/v2/internal/credentials/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	debugmonitoring "github.com/lotekrelay/icebath/v2/internal/debug/monitoring"
	debugrunner "github.com/lotekrelay/icebath/v2/internal/debug/runner"
	debugserver "github.com/lotekrelay/icebath/v2/internal/debug/server"
	debugslash "github.com/lotekrelay/icebath/v2/internal/debug/slash"
	debugstatus "github.com/lotekrelay/icebath/v2/internal/debug/status"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationdoctor "github.com/lotekrelay/icebath/v2/internal/delegation/doctor"
	delegationstatus "github.com/lotekrelay/icebath/v2/internal/delegation/status"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsbackup "github.com/lotekrelay/icebath/v2/internal/diagnostics/backup"
	diagnosticsdoctor "github.com/lotekrelay/icebath/v2/internal/diagnostics/doctor"
	diagnosticsserver "github.com/lotekrelay/icebath/v2/internal/diagnostics/server"
	diagnosticsslash "github.com/lotekrelay/icebath/v2/internal/diagnostics/slash"
	diagnosticsstatus "github.com/lotekrelay/icebath/v2/internal/diagnostics/status"
	diagnosticsuninstall "github.com/lotekrelay/icebath/v2/internal/diagnostics/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	doctorslash "github.com/lotekrelay/icebath/v2/internal/doctor/slash"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsbackup "github.com/lotekrelay/icebath/v2/internal/extensions/backup"
	extensionsdoctor "github.com/lotekrelay/icebath/v2/internal/extensions/doctor"
	extensionsmonitoring "github.com/lotekrelay/icebath/v2/internal/extensions/monitoring"
	extensionspause "github.com/lotekrelay/icebath/v2/internal/extensions/pause"
	extensionssecurity "github.com/lotekrelay/icebath/v2/internal/extensions/security"
	extensionsserver "github.com/lotekrelay/icebath/v2/internal/extensions/server"
	extensionsslash "github.com/lotekrelay/icebath/v2/internal/extensions/slash"
	extensionsstatus "github.com/lotekrelay/icebath/v2/internal/extensions/status"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessbackup "github.com/lotekrelay/icebath/v2/internal/gateway/access/backup"
	accessmigrate "github.com/lotekrelay/icebath/v2/internal/gateway/access/migrate"
	accesssecurity "github.com/lotekrelay/icebath/v2/internal/gateway/access/security"
	accessserver "github.com/lotekrelay/icebath/v2/internal/gateway/access/server"
	accessslash "github.com/lotekrelay/icebath/v2/internal/gateway/access/slash"
	accessstatus "github.com/lotekrelay/icebath/v2/internal/gateway/access/status"
	gatewaybackup "github.com/lotekrelay/icebath/v2/internal/gateway/backup"
	gatewaydoctor "github.com/lotekrelay/icebath/v2/internal/gateway/doctor"
	gatewayextensions "github.com/lotekrelay/icebath/v2/internal/gateway/extensions"
	gatewaymonitoring "github.com/lotekrelay/icebath/v2/internal/gateway/monitoring"
	gatewaypause "github.com/lotekrelay/icebath/v2/internal/gateway/pause"
	gatewayprompt "github.com/lotekrelay/icebath/v2/internal/gateway/prompt"
	gatewaysecurity "github.com/lotekrelay/icebath/v2/internal/gateway/security"
	gatewayserver "github.com/lotekrelay/icebath/v2/internal/gateway/server"
	gatewaysetup "github.com/lotekrelay/icebath/v2/internal/gateway/setup"
	gatewaysetupserver "github.com/lotekrelay/icebath/v2/internal/gateway/setup/server"
	gatewaysetupslash "github.com/lotekrelay/icebath/v2/internal/gateway/setup/slash"
	gatewayslash "github.com/lotekrelay/icebath/v2/internal/gateway/slash"
	gatewaystatus "github.com/lotekrelay/icebath/v2/internal/gateway/status"
	gatewayuninstall "github.com/lotekrelay/icebath/v2/internal/gateway/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationbackup "github.com/lotekrelay/icebath/v2/internal/generation/backup"
	generationdoctor "github.com/lotekrelay/icebath/v2/internal/generation/doctor"
	generationstatus "github.com/lotekrelay/icebath/v2/internal/generation/status"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	hooksbackup "github.com/lotekrelay/icebath/v2/internal/hooks/backup"
	hooksstatus "github.com/lotekrelay/icebath/v2/internal/hooks/status"
	"github.com/lotekrelay/icebath/v2/internal/install"
	installdoctor "github.com/lotekrelay/icebath/v2/internal/install/doctor"
	installserver "github.com/lotekrelay/icebath/v2/internal/install/server"
	installsetup "github.com/lotekrelay/icebath/v2/internal/install/setup"
	installslash "github.com/lotekrelay/icebath/v2/internal/install/slash"
	installstatus "github.com/lotekrelay/icebath/v2/internal/install/status"
	installuninstall "github.com/lotekrelay/icebath/v2/internal/install/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesbackup "github.com/lotekrelay/icebath/v2/internal/languages/backup"
	languagesdoctor "github.com/lotekrelay/icebath/v2/internal/languages/doctor"
	languagesprompt "github.com/lotekrelay/icebath/v2/internal/languages/prompt"
	languagessecurity "github.com/lotekrelay/icebath/v2/internal/languages/security"
	languagesserver "github.com/lotekrelay/icebath/v2/internal/languages/server"
	languagessetup "github.com/lotekrelay/icebath/v2/internal/languages/setup"
	languagesslash "github.com/lotekrelay/icebath/v2/internal/languages/slash"
	languagesstatus "github.com/lotekrelay/icebath/v2/internal/languages/status"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	logsbackup "github.com/lotekrelay/icebath/v2/internal/logs/backup"
	logsdoctor "github.com/lotekrelay/icebath/v2/internal/logs/doctor"
	logsmonitoring "github.com/lotekrelay/icebath/v2/internal/logs/monitoring"
	logssecurity "github.com/lotekrelay/icebath/v2/internal/logs/security"
	logsserver "github.com/lotekrelay/icebath/v2/internal/logs/server"
	logsslash "github.com/lotekrelay/icebath/v2/internal/logs/slash"
	logsstatus "github.com/lotekrelay/icebath/v2/internal/logs/status"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mediacachebackup "github.com/lotekrelay/icebath/v2/internal/mediacache/backup"
	mediacacheconfig "github.com/lotekrelay/icebath/v2/internal/mediacache/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryauxiliary "github.com/lotekrelay/icebath/v2/internal/memory/auxiliary"
	memorybackup "github.com/lotekrelay/icebath/v2/internal/memory/backup"
	memorydoctor "github.com/lotekrelay/icebath/v2/internal/memory/doctor"
	memorymigrate "github.com/lotekrelay/icebath/v2/internal/memory/migrate"
	memorymonitoring "github.com/lotekrelay/icebath/v2/internal/memory/monitoring"
	memoryserver "github.com/lotekrelay/icebath/v2/internal/memory/server"
	memorysetup "github.com/lotekrelay/icebath/v2/internal/memory/setup"
	memoryslash "github.com/lotekrelay/icebath/v2/internal/memory/slash"
	memorystatus "github.com/lotekrelay/icebath/v2/internal/memory/status"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migratebackup "github.com/lotekrelay/icebath/v2/internal/migrate/backup"
	migratedoctor "github.com/lotekrelay/icebath/v2/internal/migrate/doctor"
	migratesecurity "github.com/lotekrelay/icebath/v2/internal/migrate/security"
	migrateserver "github.com/lotekrelay/icebath/v2/internal/migrate/server"
	migratesetup "github.com/lotekrelay/icebath/v2/internal/migrate/setup"
	migrateslash "github.com/lotekrelay/icebath/v2/internal/migrate/slash"
	migratestatus "github.com/lotekrelay/icebath/v2/internal/migrate/status"
	migrateuninstall "github.com/lotekrelay/icebath/v2/internal/migrate/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsdoctor "github.com/lotekrelay/icebath/v2/internal/models/doctor"
	modelsmonitoring "github.com/lotekrelay/icebath/v2/internal/models/monitoring"
	modelsstatus "github.com/lotekrelay/icebath/v2/internal/models/status"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringbackup "github.com/lotekrelay/icebath/v2/internal/monitoring/backup"
	monitoringdoctor "github.com/lotekrelay/icebath/v2/internal/monitoring/doctor"
	monitoringrunner "github.com/lotekrelay/icebath/v2/internal/monitoring/runner"
	monitoringsecurity "github.com/lotekrelay/icebath/v2/internal/monitoring/security"
	monitoringserver "github.com/lotekrelay/icebath/v2/internal/monitoring/server"
	monitoringslash "github.com/lotekrelay/icebath/v2/internal/monitoring/slash"
	monitoringstatus "github.com/lotekrelay/icebath/v2/internal/monitoring/status"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	msgraphapi "github.com/lotekrelay/icebath/v2/internal/msgraph/api"
	msgraphbackup "github.com/lotekrelay/icebath/v2/internal/msgraph/backup"
	msgraphdoctor "github.com/lotekrelay/icebath/v2/internal/msgraph/doctor"
	msgraphmonitoring "github.com/lotekrelay/icebath/v2/internal/msgraph/monitoring"
	msgraphrunner "github.com/lotekrelay/icebath/v2/internal/msgraph/runner"
	msgraphsecurity "github.com/lotekrelay/icebath/v2/internal/msgraph/security"
	msgraphstatus "github.com/lotekrelay/icebath/v2/internal/msgraph/status"
	msgraphuninstall "github.com/lotekrelay/icebath/v2/internal/msgraph/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/network"
	networkdoctor "github.com/lotekrelay/icebath/v2/internal/network/doctor"
	networkstatus "github.com/lotekrelay/icebath/v2/internal/network/status"
	networkterminal "github.com/lotekrelay/icebath/v2/internal/network/terminal"
	osvconfig "github.com/lotekrelay/icebath/v2/internal/osv/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesbackup "github.com/lotekrelay/icebath/v2/internal/packages/backup"
	packagesdoctor "github.com/lotekrelay/icebath/v2/internal/packages/doctor"
	packagesrunner "github.com/lotekrelay/icebath/v2/internal/packages/runner"
	packagessecurity "github.com/lotekrelay/icebath/v2/internal/packages/security"
	packagesserver "github.com/lotekrelay/icebath/v2/internal/packages/server"
	packagesslash "github.com/lotekrelay/icebath/v2/internal/packages/slash"
	packagesstatus "github.com/lotekrelay/icebath/v2/internal/packages/status"
	packagesuninstall "github.com/lotekrelay/icebath/v2/internal/packages/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pausebackup "github.com/lotekrelay/icebath/v2/internal/pause/backup"
	pausedoctor "github.com/lotekrelay/icebath/v2/internal/pause/doctor"
	pausemonitoring "github.com/lotekrelay/icebath/v2/internal/pause/monitoring"
	pauserunner "github.com/lotekrelay/icebath/v2/internal/pause/runner"
	pausesecurity "github.com/lotekrelay/icebath/v2/internal/pause/security"
	pauseserver "github.com/lotekrelay/icebath/v2/internal/pause/server"
	pauseslash "github.com/lotekrelay/icebath/v2/internal/pause/slash"
	pausestatus "github.com/lotekrelay/icebath/v2/internal/pause/status"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	peersdoctor "github.com/lotekrelay/icebath/v2/internal/peers/doctor"
	peersmonitoring "github.com/lotekrelay/icebath/v2/internal/peers/monitoring"
	peerssecurity "github.com/lotekrelay/icebath/v2/internal/peers/security"
	peersserver "github.com/lotekrelay/icebath/v2/internal/peers/server"
	peersslash "github.com/lotekrelay/icebath/v2/internal/peers/slash"
	peersstatus "github.com/lotekrelay/icebath/v2/internal/peers/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults"
	powerconfig "github.com/lotekrelay/icebath/v2/internal/power/config"
	powerdoctor "github.com/lotekrelay/icebath/v2/internal/power/doctor"
	powermonitoring "github.com/lotekrelay/icebath/v2/internal/power/monitoring"
	powerstatus "github.com/lotekrelay/icebath/v2/internal/power/status"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	profileauxiliary "github.com/lotekrelay/icebath/v2/internal/profile/auxiliary"
	profilebackup "github.com/lotekrelay/icebath/v2/internal/profile/backup"
	profiledescribe "github.com/lotekrelay/icebath/v2/internal/profile/describe"
	profiledoctor "github.com/lotekrelay/icebath/v2/internal/profile/doctor"
	profilemonitoring "github.com/lotekrelay/icebath/v2/internal/profile/monitoring"
	profileserver "github.com/lotekrelay/icebath/v2/internal/profile/server"
	profileslash "github.com/lotekrelay/icebath/v2/internal/profile/slash"
	profilestatus "github.com/lotekrelay/icebath/v2/internal/profile/status"
	profileuninstall "github.com/lotekrelay/icebath/v2/internal/profile/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	projectsbackup "github.com/lotekrelay/icebath/v2/internal/projects/backup"
	projectsdoctor "github.com/lotekrelay/icebath/v2/internal/projects/doctor"
	projectshooks "github.com/lotekrelay/icebath/v2/internal/projects/hooks"
	projectsstatus "github.com/lotekrelay/icebath/v2/internal/projects/status"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	promptmonitoring "github.com/lotekrelay/icebath/v2/internal/prompt/monitoring"
	promptserver "github.com/lotekrelay/icebath/v2/internal/prompt/server"
	promptslash "github.com/lotekrelay/icebath/v2/internal/prompt/slash"
	promptstatus "github.com/lotekrelay/icebath/v2/internal/prompt/status"
	promptcacheconfig "github.com/lotekrelay/icebath/v2/internal/promptcache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerbackup "github.com/lotekrelay/icebath/v2/internal/provider/backup"
	providerdoctor "github.com/lotekrelay/icebath/v2/internal/provider/doctor"
	providermigrate "github.com/lotekrelay/icebath/v2/internal/provider/migrate"
	providersecurity "github.com/lotekrelay/icebath/v2/internal/provider/security"
	providerserver "github.com/lotekrelay/icebath/v2/internal/provider/server"
	providerslash "github.com/lotekrelay/icebath/v2/internal/provider/slash"
	providerstatus "github.com/lotekrelay/icebath/v2/internal/provider/status"
	"github.com/lotekrelay/icebath/v2/internal/proxy"
	proxydoctor "github.com/lotekrelay/icebath/v2/internal/proxy/doctor"
	proxyserver "github.com/lotekrelay/icebath/v2/internal/proxy/server"
	proxyslash "github.com/lotekrelay/icebath/v2/internal/proxy/slash"
	proxystatus "github.com/lotekrelay/icebath/v2/internal/proxy/status"
	"github.com/lotekrelay/icebath/v2/internal/references"
	referencesdoctor "github.com/lotekrelay/icebath/v2/internal/references/doctor"
	referencesmonitoring "github.com/lotekrelay/icebath/v2/internal/references/monitoring"
	referencessecurity "github.com/lotekrelay/icebath/v2/internal/references/security"
	referencesserver "github.com/lotekrelay/icebath/v2/internal/references/server"
	referencesstatus "github.com/lotekrelay/icebath/v2/internal/references/status"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	remotebackup "github.com/lotekrelay/icebath/v2/internal/remote/backup"
	remotedoctor "github.com/lotekrelay/icebath/v2/internal/remote/doctor"
	remotesecurity "github.com/lotekrelay/icebath/v2/internal/remote/security"
	remoteserver "github.com/lotekrelay/icebath/v2/internal/remote/server"
	remoteslash "github.com/lotekrelay/icebath/v2/internal/remote/slash"
	remotestatus "github.com/lotekrelay/icebath/v2/internal/remote/status"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	runnerbackup "github.com/lotekrelay/icebath/v2/internal/runner/backup"
	runnerdoctor "github.com/lotekrelay/icebath/v2/internal/runner/doctor"
	runnermonitoring "github.com/lotekrelay/icebath/v2/internal/runner/monitoring"
	runnerpause "github.com/lotekrelay/icebath/v2/internal/runner/pause"
	runnersecurity "github.com/lotekrelay/icebath/v2/internal/runner/security"
	runnerserver "github.com/lotekrelay/icebath/v2/internal/runner/server"
	runnerslash "github.com/lotekrelay/icebath/v2/internal/runner/slash"
	runnerstatus "github.com/lotekrelay/icebath/v2/internal/runner/status"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsdoctor "github.com/lotekrelay/icebath/v2/internal/secrets/doctor"
	secretsserver "github.com/lotekrelay/icebath/v2/internal/secrets/server"
	secretsslash "github.com/lotekrelay/icebath/v2/internal/secrets/slash"
	secretsstatus "github.com/lotekrelay/icebath/v2/internal/secrets/status"
	"github.com/lotekrelay/icebath/v2/internal/security"
	securityapi "github.com/lotekrelay/icebath/v2/internal/security/api"
	securitydoctor "github.com/lotekrelay/icebath/v2/internal/security/doctor"
	securitymonitoring "github.com/lotekrelay/icebath/v2/internal/security/monitoring"
	securityserver "github.com/lotekrelay/icebath/v2/internal/security/server"
	securityslash "github.com/lotekrelay/icebath/v2/internal/security/slash"
	securitystatus "github.com/lotekrelay/icebath/v2/internal/security/status"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverdoctor "github.com/lotekrelay/icebath/v2/internal/server/doctor"
	servermachine "github.com/lotekrelay/icebath/v2/internal/server/machine"
	servermonitoring "github.com/lotekrelay/icebath/v2/internal/server/monitoring"
	serversecurity "github.com/lotekrelay/icebath/v2/internal/server/security"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	serverslash "github.com/lotekrelay/icebath/v2/internal/server/slash"
	serverstatus "github.com/lotekrelay/icebath/v2/internal/server/status"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsbackup "github.com/lotekrelay/icebath/v2/internal/sessions/backup"
	sessionsdoctor "github.com/lotekrelay/icebath/v2/internal/sessions/doctor"
	sessionsmigrate "github.com/lotekrelay/icebath/v2/internal/sessions/migrate"
	sessionsmonitoring "github.com/lotekrelay/icebath/v2/internal/sessions/monitoring"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	sessionsslash "github.com/lotekrelay/icebath/v2/internal/sessions/slash"
	sessionsstatus "github.com/lotekrelay/icebath/v2/internal/sessions/status"
	sessionsuninstall "github.com/lotekrelay/icebath/v2/internal/sessions/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	setupbackup "github.com/lotekrelay/icebath/v2/internal/setup/backup"
	setupdoctor "github.com/lotekrelay/icebath/v2/internal/setup/doctor"
	setupserver "github.com/lotekrelay/icebath/v2/internal/setup/server"
	setupslash "github.com/lotekrelay/icebath/v2/internal/setup/slash"
	setupstatus "github.com/lotekrelay/icebath/v2/internal/setup/status"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	shellpathbackup "github.com/lotekrelay/icebath/v2/internal/shellpath/backup"
	shellpathdoctor "github.com/lotekrelay/icebath/v2/internal/shellpath/doctor"
	shellpathsecurity "github.com/lotekrelay/icebath/v2/internal/shellpath/security"
	shellpathserver "github.com/lotekrelay/icebath/v2/internal/shellpath/server"
	shellpathslash "github.com/lotekrelay/icebath/v2/internal/shellpath/slash"
	shellpathstatus "github.com/lotekrelay/icebath/v2/internal/shellpath/status"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsbackup "github.com/lotekrelay/icebath/v2/internal/skills/backup"
	skillsmonitoring "github.com/lotekrelay/icebath/v2/internal/skills/monitoring"
	skillssecurity "github.com/lotekrelay/icebath/v2/internal/skills/security"
	skillssetup "github.com/lotekrelay/icebath/v2/internal/skills/setup"
	skillsstatus "github.com/lotekrelay/icebath/v2/internal/skills/status"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	slashdoctor "github.com/lotekrelay/icebath/v2/internal/slash/doctor"
	slashserver "github.com/lotekrelay/icebath/v2/internal/slash/server"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechbackup "github.com/lotekrelay/icebath/v2/internal/speech/backup"
	speechdoctor "github.com/lotekrelay/icebath/v2/internal/speech/doctor"
	speechmigrate "github.com/lotekrelay/icebath/v2/internal/speech/migrate"
	speechserver "github.com/lotekrelay/icebath/v2/internal/speech/server"
	speechsetup "github.com/lotekrelay/icebath/v2/internal/speech/setup"
	speechslash "github.com/lotekrelay/icebath/v2/internal/speech/slash"
	speechstatus "github.com/lotekrelay/icebath/v2/internal/speech/status"
	speechvoice "github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/internal/status"
	statusreport "github.com/lotekrelay/icebath/v2/internal/status/report"
	statusrunner "github.com/lotekrelay/icebath/v2/internal/status/runner"
	statusserver "github.com/lotekrelay/icebath/v2/internal/status/server"
	statusslash "github.com/lotekrelay/icebath/v2/internal/status/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalbackup "github.com/lotekrelay/icebath/v2/internal/terminal/backup"
	terminaldoctor "github.com/lotekrelay/icebath/v2/internal/terminal/doctor"
	terminalmonitoring "github.com/lotekrelay/icebath/v2/internal/terminal/monitoring"
	terminalsecurity "github.com/lotekrelay/icebath/v2/internal/terminal/security"
	terminalserver "github.com/lotekrelay/icebath/v2/internal/terminal/server"
	terminalsetup "github.com/lotekrelay/icebath/v2/internal/terminal/setup"
	terminalslash "github.com/lotekrelay/icebath/v2/internal/terminal/slash"
	terminalstatus "github.com/lotekrelay/icebath/v2/internal/terminal/status"
	terminaluninstall "github.com/lotekrelay/icebath/v2/internal/terminal/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	tokenizersbackup "github.com/lotekrelay/icebath/v2/internal/tokenizers/backup"
	tokenizersdoctor "github.com/lotekrelay/icebath/v2/internal/tokenizers/doctor"
	tokenizerspackages "github.com/lotekrelay/icebath/v2/internal/tokenizers/packages"
	tokenizersstatus "github.com/lotekrelay/icebath/v2/internal/tokenizers/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsdoctor "github.com/lotekrelay/icebath/v2/internal/tools/doctor"
	documentuninstall "github.com/lotekrelay/icebath/v2/internal/tools/document/uninstall"
	toolsmonitoring "github.com/lotekrelay/icebath/v2/internal/tools/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	redactdoctor "github.com/lotekrelay/icebath/v2/internal/tools/redact/doctor"
	redactstatus "github.com/lotekrelay/icebath/v2/internal/tools/redact/status"
	toolssecurity "github.com/lotekrelay/icebath/v2/internal/tools/security"
	toolsserver "github.com/lotekrelay/icebath/v2/internal/tools/server"
	toolssetup "github.com/lotekrelay/icebath/v2/internal/tools/setup"
	toolsslash "github.com/lotekrelay/icebath/v2/internal/tools/slash"
	toolsstatus "github.com/lotekrelay/icebath/v2/internal/tools/status"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesauxiliary "github.com/lotekrelay/icebath/v2/internal/trajectories/auxiliary"
	trajectoriesbackup "github.com/lotekrelay/icebath/v2/internal/trajectories/backup"
	trajectoriesdoctor "github.com/lotekrelay/icebath/v2/internal/trajectories/doctor"
	trajectoriesmonitoring "github.com/lotekrelay/icebath/v2/internal/trajectories/monitoring"
	trajectoriespause "github.com/lotekrelay/icebath/v2/internal/trajectories/pause"
	trajectoriesrunner "github.com/lotekrelay/icebath/v2/internal/trajectories/runner"
	trajectoriessecurity "github.com/lotekrelay/icebath/v2/internal/trajectories/security"
	trajectoriesserver "github.com/lotekrelay/icebath/v2/internal/trajectories/server"
	trajectoriesslash "github.com/lotekrelay/icebath/v2/internal/trajectories/slash"
	trajectoriesstatus "github.com/lotekrelay/icebath/v2/internal/trajectories/status"
	trajectoriesuninstall "github.com/lotekrelay/icebath/v2/internal/trajectories/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	uninstallbackup "github.com/lotekrelay/icebath/v2/internal/uninstall/backup"
	uninstalldoctor "github.com/lotekrelay/icebath/v2/internal/uninstall/doctor"
	uninstallserver "github.com/lotekrelay/icebath/v2/internal/uninstall/server"
	uninstallslash "github.com/lotekrelay/icebath/v2/internal/uninstall/slash"
	uninstallstatus "github.com/lotekrelay/icebath/v2/internal/uninstall/status"
	"github.com/lotekrelay/icebath/v2/internal/update"
	updatebackup "github.com/lotekrelay/icebath/v2/internal/update/backup"
	updatedoctor "github.com/lotekrelay/icebath/v2/internal/update/doctor"
	updatemonitoring "github.com/lotekrelay/icebath/v2/internal/update/monitoring"
	updatesecurity "github.com/lotekrelay/icebath/v2/internal/update/security"
	updateserver "github.com/lotekrelay/icebath/v2/internal/update/server"
	updateslash "github.com/lotekrelay/icebath/v2/internal/update/slash"
	updatestatus "github.com/lotekrelay/icebath/v2/internal/update/status"
	updateuninstall "github.com/lotekrelay/icebath/v2/internal/update/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	vaultbackup "github.com/lotekrelay/icebath/v2/internal/vault/backup"
	vaultdoctor "github.com/lotekrelay/icebath/v2/internal/vault/doctor"
	vaultsecurity "github.com/lotekrelay/icebath/v2/internal/vault/security"
	vaultserver "github.com/lotekrelay/icebath/v2/internal/vault/server"
	vaultslash "github.com/lotekrelay/icebath/v2/internal/vault/slash"
	vaultstatus "github.com/lotekrelay/icebath/v2/internal/vault/status"
	vaultuninstall "github.com/lotekrelay/icebath/v2/internal/vault/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webdoctor "github.com/lotekrelay/icebath/v2/internal/web/doctor"
	webstatus "github.com/lotekrelay/icebath/v2/internal/web/status"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	worktreesbackup "github.com/lotekrelay/icebath/v2/internal/worktrees/backup"
	worktreesrunner "github.com/lotekrelay/icebath/v2/internal/worktrees/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Compose constructs the core hosts, registers every plugin facet, and wires the hosts together without starting a listener
// or opening a store.
func Compose(ctx context.Context, end context.CancelFunc, cfg *config.Config) *Program {
	prog := &Program{ctx: ctx, end: end, Config: cfg}
	// Grant startup watchdog leases for remote config fetches and default image seeding.
	cfg.Leasing(launch.StartupOf(ctx).Lease)
	prog.initCoreHosts()
	prog.wireRuntimeAndExtensions()
	prog.wireDiagnosticsAndLifecycle()

	regs := prog.buildRegistries()
	prog.Registries = regs
	// Changing hands the projects host the carrier it raises a projects change on when another process rewrote projects.json.
	prog.pj.Changing(regs.Changes)
	// Changing hands the skills host the carrier it raises skills changes on after every skill write and noticed rescan.
	prog.sk.Changing(regs.Changes)
	// Changing hands the gateway the carrier it raises chat app list changes on, and its pairing store pairing changes.
	prog.gw.Changing(regs.Changes)
	// Changing hands the languages host the carrier it raises a languages change on whenever a client carries other catalogs or drops them.
	prog.lh.Changing(regs.Changes)
	defaults.Register(regs)
	// Declaring hands the masker the token shapes plugins declare for the services they speak to, read once every plugin registered.
	prog.rd.Declaring(cfg.CredentialShapes)
	// Lazily has the masker read the patterns extensions added at its first use, so composing reads no profile and no extension.
	prog.rd.Lazily()

	prog.wireFacets()
	// Naming tells the prompt host how to read the variables that credentials and settings declare, so the threat scanner knows which
	// variables a command that unsets them would take from the agent. The scanner reads them on its first scan.
	prog.pm.Naming(func() []string { return prompt.DeclaredEnv(cfg) })
	// Screening hands memory the prompt host, so the built-in note stores screen entries with that same scanner.
	prog.mh.Screening(prog.pm)
	prog.stopFn = func() error {
		if prog.stopStatus != nil {
			// Stop status reporting before tearing down the runner and server.
			prog.stopStatus()
		}
		// Closing the server ends the open sessions, whose close hooks queue memory commits and may keep running in the background.
		// Closing the peers stops following the runs started on peers, which the server keeps in each profile. Closing the first run ends
		// the setup inspections and checks still running and waits for them, since they read the settings and the stores closed below.
		closed := errors.Join(prog.up.Close(), prog.sh.Close(), prog.mg.Close(), prog.pe.Close(), prog.rn.Close(), prog.Server.Close(),
			prog.fr.Close())
		// Let those hooks finish or stop them, then drain the memory work they queued, before the stores they use close.
		prog.hk.Settle()
		return errors.Join(
			closed, prog.sp.Close(), prog.m.Close(), prog.mh.Close(), prog.pr.Close(), prog.tl.Close(), prog.bd.Close(), prog.tm.Close(),
			prog.ex.Close(), prog.spills.Close(), prog.s.Close(), prog.va.Close(), prog.cr.Close(), prog.hk.Close(), prog.sk.Close(),
			prog.Server.End(), prog.nw.Close(), prog.di.Close(), prog.Config.Close(),
			prog.lg.Close(),
		)
	}
	return prog
}

func (p *Program) initCoreHosts() {
	cfg := p.Config
	p.nw = network.New(cfg)
	osvconfig.Register(cfg)
	powerconfig.Register(cfg)
	mediacacheconfig.Register(cfg)
	credentialsconfig.Register(cfg)
	promptcacheconfig.Register(cfg)

	p.lg = logs.New(cfg)
	p.di = diagnostics.New(cfg)
	p.pr = profile.New(cfg)
	// Preserve file modes required by package managers or containers.
	cfg.KeepModes(func() string { return profile.Kept(cfg) })
	// A profile a plugin runs elsewhere has none of its keys read and none of its commands started on this host.
	cfg.UseAway(func(home string) config.Away {
		if away := profile.AwayAt(home); away != nil {
			return away
		}
		return nil
	})
	p.pr.Register(p.lg)
	p.rm = remote.New(cfg)
	// The server a profile's clients use on this computer leaves with the profile.
	p.pr.Register(p.rm)
	p.Server = server.New(cfg)

	p.p = provider.New(cfg)
	cfg.Launching(p.p.Registry.LaunchEnv)
	p.t = transport.New(cfg)
	p.t.Describe(&p.p.Registry)
	p.cr = credentials.New()
	p.cr.Keep(cfg)
	// A key command a profile a plugin runs elsewhere names is never run on this host.
	p.cr.Elsewhere(func(name string) string {
		if away := cfg.In(name).Away(); away != nil {
			return away.Error()
		}
		return ""
	})
	p.m = models.New(cfg, &p.p.Registry)
	p.cr.Know(p.m)
	// Share model metadata with transport for keep-alive replay limits.
	p.t.Know(p.m)
	// Allow named profiles without dedicated accounts to fall back to default profile accounts.
	p.cr.Lend(&p.p.Registry)

	p.hk = hooks.New(cfg)
	p.hk.Register(hooks.Sites(slices.Concat(
		tools.Fires, sessions.Fires, auxiliary.Fires, approvals.Fires, terminal.Fires,
		skills.Fires, projectshooks.Fires, speech.Fires, credentials.Fires, gateway.Fires,
	)))
	p.cr.Hooking(p.hk)

	p.tl = tools.New(cfg, p.hk)
	p.s = sessions.New(cfg, p.hk)
	// Run background store work under the process context so the startup watchdog monitors it.
	p.s.Within(p.ctx)
	// Verify profile existence before writing session records.
	p.s.Profiling(p.pr.Exists)
	p.sl = slash.New()
	p.pm = prompt.New()
	p.w = web.New(cfg)
	p.ax = auxiliary.New(cfg, &p.p.Registry, p.m, p.hk)
	p.ax.Register(sessions.Titles{})
	p.pr.Register(p.ax)

	p.ap = approvals.New(cfg, p.ax, p.hk)
	p.tm = terminal.New(cfg, p.hk)
	// Register callback identifying background commands launched in separate scopes that outlive their parent run.
	p.Server.Spawns(p.tm.Scoped)
	// Exclude provider, speech, and secret store credential variables from child command environments.
	p.tm.Managing(func(cfg *config.Config) []string {
		return slices.Concat(p.p.Registry.CredentialEnv(), p.sp.CredentialEnv(cfg), p.sc.CredentialEnv(cfg))
	})
	networkterminal.Register(p.tm)
	p.pr.Spawning(p.tm.ChildEnv)

	p.pk = packages.New(cfg)
	p.pk.Spawning(p.tm.ChildEnv)
	p.pk.Sudoing(p.tm.Sudo)
	p.sk = skills.New(cfg, &p.tl.Registry, p.pk, p.hk)
	// Fence gives the skills fence the settings without reading them, so this process's first command, writing tool run or sudo check
	// protects the active profile's locked skills, and every earlier profile's locked skills, before it goes ahead.
	p.sk.Fence(cfg)
	// Pass non-passthrough provider key names to the skills guard.
	p.sk.ProviderKeys(func(cfg *config.Config) []string {
		passed := p.tm.Passthrough(cfg)
		return slices.DeleteFunc(p.p.Registry.CredentialEnv(), func(name string) bool { return passed[name] })
	})
	p.mc = mcp.New()
	// Hand the MCP host where this server listens, which the addresses of its MCP endpoint at /v1/mcp are built from.
	p.mc.Listening(func() string { at, _ := p.Server.Serving(); return at })
	p.cx = contexts.New(cfg, &p.tl.Registry)
	p.ln = launch.New(cfg)
}

func (p *Program) wireRuntimeAndExtensions() {
	cfg := p.Config
	p.wt = worktrees.New(cfg, p.s, p.tm)
	p.pr.Register(worktrees.Profiles{Worktrees: p.wt})
	p.pj = projects.New(cfg, p.s, p.tm)
	p.s.Placing(p.pj.Folder)
	// Verify project membership before filing imported sessions under a project.
	p.s.Filing(p.pj.Filed)
	p.pj.Guarding(p.tl.Registry.Unreadable)
	projectshooks.Register(p.pj, p.hk)

	p.sc = secrets.New(cfg)
	// Run background store fetches under the process context.
	p.sc.Within(p.ctx)
	// Hand the terminal the variables secret stores supply, for children meant to read them (stdio MCP servers).
	p.tm.Sourcing(func(cfg *config.Config) map[string]string { return p.sc.Report(cfg).Values })
	// Hand the terminal the session store's compression chains, so a continued conversation keeps its processes, results and folder.
	p.tm.Lineage(func(ctx context.Context, cfg *config.Config, session string) []string {
		store, err := p.s.Of(cfg)
		if err != nil {
			return nil
		}
		chain, err := store.Lineage(ctx, session)
		if err != nil {
			return nil
		}
		return chain
	})
	p.va = vault.New(cfg)
	p.pr.Register(p.sc)
	p.pr.Register(p.va)
	p.pr.Register(p.tm)
	p.pr.Register(p.s)
	p.s.OnRelease(p.tm.Release)
	p.s.OnRelease(p.sk.Release)
	p.s.OnRelease(p.va.Release)
	p.s.OnRelease(p.ap.Release)
	// Garbage-collect spilled tool outputs from deleted sessions in the background.
	p.s.OnDeleted(func(cfg *config.Config) {
		if store, err := p.s.Of(cfg); err == nil {
			p.spills.Collect(p.ctx, cfg, store)
		}
	})

	p.br = browser.New(cfg, p.pk)
	p.bd = botdesktop.New(cfg, p.tm, p.br)
	p.pr.Register(botdesktop.Profiles{Desktop: p.bd})
	p.pr.Register(credentials.Profiles{Credentials: p.cr, Providers: &p.p.Registry, Config: cfg})

	p.dl = delegation.New(cfg)
	p.gn = generation.New(cfg)
	p.sp = speech.New(cfg, p.pk, p.tm, &p.p.Registry, &p.cr.Registry, &p.t.Registry, p.ax, p.hk, &p.tl.Registry)
	p.pr.Register(speech.Profiles{Config: cfg})

	p.rn = runner.New(cfg, &p.tl.Registry, &p.s.Registry, p.tm)
	// Notices hands the runner how its service watch loop opens its file and database watchers, which it does when its services start.
	p.rn.Notices(fsx.NewWatch, fsx.NewNameWatch)
	// The run drain of a stop a signal began fits inside launchd's live exit timeout, which kills the stop at its end.
	p.rn.Budgeting(p.di.StopBudget)
	// Scheduled jobs and API runs finish on their own at a stop only while the shutdown watchdog's leash leaves time for the teardown.
	p.rn.Leashed(p.di.LeashLeft)
	p.pr.Register(p.rn)
	p.rn.Using(p.pr.Using)
	// Profile listings show whether a live process runs each profile's schedules and chat apps.
	p.pr.Serving(p.rn.Served)
	p.pr.Working(func() []string {
		if !p.storing.Load() {
			return nil
		}
		var names []string
		for _, session := range ownedSessions(p.s, "") {
			if session.GetOwner().GetProcess() == p.self.Key() && !slices.Contains(names, session.GetProfile()) {
				names = append(names, session.GetProfile())
			}
		}
		return names
	})
	p.s.OnOwning(p.pr.Worked)
	p.pr.Elsewhere(func(name string) string {
		if why := p.rn.Elsewhere(name); why != "" {
			return why
		}
		for _, session := range ownedSessions(p.s, name) {
			switch owner := session.GetOwner(); {
			case owner.GetProcess() == p.self.Key():
			case owner.GetPurpose() == running.AsServer:
				return "The server is running a session for the profile " + name + ". Close it there, or wait for it to finish."
			default:
				return "Another program is running a session for the profile " + name + ". Close it there, or wait for it to finish."
			}
		}
		return ""
	})
	p.s.Noticing(p.Server.Notices)
	p.tl.Placing(p.rn.Places)
	p.s.Naming(p.rn.Places)
	p.s.Skilling(p.sk.Insights)
	p.sk.Telling(p.Server.Notices.Tell)

	p.ga = access.New(cfg)
	p.pr.Register(p.ga)
	p.gw = gateway.New(cfg, p.rn, &p.s.Registry, &p.tl.Registry, p.ga, p.tm, p.hk, &p.sl.Registry)
	// Clear chat app routes when sessions move to another profile.
	p.s.OnMoved(p.gw.Moved)
	p.rn.Register(p.gw)
	// Recurring prompts set from a chat stop firing while the person who set them may no longer write in that chat.
	p.rn.Register(&gateway.Senders{Gateway: p.gw})
	p.pr.Register(gateway.Profiles{Gateway: p.gw})
	p.rn.Screening(p.gw.Unsendable)
	p.ga.Listing(p.gw.Access)
	p.ga.Telling(p.Server.Notices.Tell)
	p.ga.Answering(p.gw.Tell)
	// Let chat command permissions know commands by their aliases and a command's forms by their own names.
	p.ga.Slashing(&p.sl.Registry)
	// Offer chat apps' private code cards to the browser vault for one-time codes during each chat turn.
	p.gw.Coding(p.br.Codes())
	// Hand /login in chats the provider accounts it fills and the sign-in flows provider plugins offer.
	p.gw.SigningIn(&p.p.Registry, p.cr.SignIns)
	// Keep the model catalogs a model list reads current while chat apps run, so a list opened from a chat is never an aged one.
	p.gw.Refreshing(p.m)

	p.ah = api.New(cfg, p.rn, &p.s.Registry, &p.p.Registry, p.tm, p.tl, &p.sk.Registry, p.gw)
	p.rn.Register(p.ah)
	// Forward subagent starts and ends into the event streams of the API runs that delegated them.
	p.hk.Register(p.ah)
	p.eh = acp.New(cfg, &p.s.Registry, &p.tl.Registry, &p.sl.Registry, p.tm)
	// The sign-in proxy forwards local apps' requests with a profile's provider sign-in, as a service the runner supervises.
	p.px = proxy.New(cfg, &p.p.Registry, &p.cr.Registry, p.rn)
	p.rn.Register(p.px)
	p.pr.Register(p.px)

	p.ex = extensions.New(cfg, &p.tl.Registry, &p.sk.Registry, p.tm, p.pk, &p.s.Registry)
	p.pr.Register(p.ex)
	p.ex.Commanding(p.sl.Commands)
	auxiliaryextensions.Register(p.ex, p.ax, &p.p.Registry, &p.t.Registry, &p.cr.Registry, p.m, &p.s.Registry)
	gatewayextensions.Register(p.ex, p.gw)

	p.mh = memory.New(cfg, p.s, p.sk)
	p.pr.Register(p.mh)
	p.cx.Remembering(p.mh.PreCompress, p.mh.Checkpoints)
	memoryauxiliary.Register(p.ax)
	p.cx.Quieting(p.pr.Busy)
	contextsrunner.Register(p.rn, p.cx)
}

func (p *Program) wireDiagnosticsAndLifecycle() {
	cfg := p.Config
	p.pe = peers.New(cfg)
	p.dr = doctor.New(cfg)
	p.su = status.New(cfg)
	p.au = security.New(cfg)
	p.bk = backup.New(cfg, backupProfileAdapter{p.pr}, backupScheduleAdapter{p.rn})
	// A running backup refuses profile deletes and data wipes until it finishes copying.
	p.pr.Register(backup.Profiles{Backup: p.bk})
	backuprunner.Register(p.rn, p.bk)
	packagesrunner.Register(p.rn, p.pk)
	// Prune idle worktrees in the repositories each profile made worktrees in.
	worktreesrunner.Register(p.rn, cfg, p.wt)

	p.un = uninstall.New(cfg, uninstallProfileAdapter{p.pr})
	// Data wipes run under the profile hold, so a running backup or live work refuses them instead of losing its folder.
	p.un.Holding(func(names []string, window string, work func() error) (int, error) {
		return p.pr.Hold(names, profile.Asking{Window: window, Others: true}, work)
	})
	p.up = update.New(cfg, p.pk, p.bk)
	p.up.Sudoing(p.tm.Sudo)
	// An update or /update restart that restarts this server marks the stop as a planned restart, so chats hear icebath is restarting.
	p.up.Restarting(p.rn.Restarting)
	// A server a forced update kills leaves no background processes behind.
	p.up.Terminating(p.tm.Terminate)
	// A restart of this server waits for the work in progress and for work that starts a turn later, such as a background delegation,
	// and the chat apps that poll settle their input before it stops.
	p.up.Working(func() string {
		if why := p.pr.Busy(); why != "" {
			return why
		}
		return p.pr.Awaited()
	})
	p.up.Settling(p.gw.Cutover)
	// A system systemd unit or a container restarts this server when it ends with the status of its restart policy.
	p.up.Exiting(p.exitWith)
	// A restart the service manager refused clears the planned restart mark, so a later stop is announced as a shutdown.
	p.up.Unrestarting(p.rn.Unrestarting)
	// /update from a chat shows its progress there and has the chat told once icebath is back on the new version.
	p.up.Asking(func(profile, session string) (update.Asker, bool) {
		ask, ok := p.gw.Asker(profile, session)
		return update.Asker(ask), ok
	})
	// /restart in a session restarts this server through its service manager once the work in progress finishes.
	p.gw.Restarting(func(ctx context.Context, ask gateway.RestartAsk) (string, error) {
		if ask.Cancel {
			return p.up.CancelRestart()
		}
		return p.up.RestartServer(ctx, update.ServerRestart{By: ask.By, Now: ask.Now, Planned: ask.Planned, Unplanned: ask.Unplanned,
			Ack: ask.Ack, Tell: ask.Tell})
	})
	// The idle watcher suspends this machine or ends a server started by hand once the server it serves arms it.
	p.rn.Register(gateway.Sleeper{Gateway: p.gw})
	// An idle server stays up for loops, heartbeats and board tasks that would start on their own.
	p.gw.Dutying(p.rn.Upcoming)
	// A session's inventory says how far behind the latest release this installation is.
	p.pm.Register(update.Inventory{Updater: p.up})
	// A session's inventory names the project that owns the session folder.
	p.pm.Register(projects.Inventory{Projects: p.pj})
	p.sh = shellpath.New(cfg, p.pk)
	// Telling gives the shell path the notices, where the tasks after an install report what they did.
	p.sh.Telling(p.Server.Notices.Tell)
	p.mg = migrate.New(cfg, p.pr, p.bk)
	p.mg.Telling(p.Server.Notices.Tell)

	p.un.Ending(p.end)
	p.di.Ending(p.end)
	p.di.Telling(func(_, text string) { p.Server.Notices.Tell("", text) })
	// Config warnings, such as a settings file that does not parse or a value that is invalid, reach every client as notices.
	cfg.Telling(func(text string) { p.Server.Notices.Tell("", text) })
	p.di.Shedding(p.m.Shed)

	p.dg = debug.New(cfg, p.su)
	debugrunner.Register(p.rn, p.dg)

	p.lh = languages.New(cfg)
	p.Server.Speaking(p.lh.Asked)
	p.Server.Accepting(p.lh.Accepting)
	p.gw.Speaking(p.lh.For)

	p.mo = monitoring.New(cfg)
	monitoringrunner.Register(p.rn, p.mo)
	p.lg.Watching(p.mo.Logged)

	p.tk = tokenizers.New(cfg, p.pk, &p.t.Registry, p.m)
	tokenizerspackages.Register(p.pk, p.tk)
	tokenizersdoctor.Register(p.dr, p.tk)
	tokenizersstatus.Register(p.su, p.tk)
	tokenizersbackup.Register(p.bk)

	p.tj = trajectories.New(cfg, p.ax, &p.p.Registry, &p.t.Registry, &p.cr.Registry, p.tk)
	trajectoriesrunner.Register(p.rn, p.tj)
	// Register trajectories with the profile registry so active compression jobs hold profile moves, deletes, and idle exits.
	p.pr.Register(trajectoriesProfileAdapter{trajectories: p.tj})
	trajectoriesauxiliary.Register(p.ax)
	profileauxiliary.Register(p.ax)

	p.rf = references.New(cfg)
	p.ps = pause.New(cfg)
	pauserunner.Register(p.rn, p.ps)
	runnerpause.Register(p.ps, p.rn)
	trajectoriespause.Register(p.ps, p.tj)
	gatewaypause.Register(p.ps, p.gw)
	extensionspause.Register(p.ps, p.ex)

	p.gr = msgraph.New(cfg, p.gw)
	msgraphrunner.Register(p.rn, p.gr)
	msgraphapi.Register(p.ah, p.gr)

	p.rd = redact.New()
	p.fr = setup.New(cfg)
}

func (p *Program) buildRegistries() *plugins.Registries {
	return plugins.New(
		p.Config, p.Server, p.pr, p.p, p.t, p.cr, p.m, p.tl, p.s, p.sl, p.pm, p.w,
		p.ax, p.tm, p.sk, p.mc, p.ap, p.pk, p.cx, p.wt, p.pj, p.sc, p.va, p.br,
		p.bd, p.dl, p.gn, p.hk, p.sp, p.rn, p.ex, p.mh, p.gw, p.ah, p.eh, p.pe, p.dr, p.su,
		p.au, p.bk, p.un, p.dg, p.lh, p.mo, p.mg, p.tj, p.tk, p.rf, p.ps, p.gr, p.rd, p.fr, p.px,
	)
}

func (p *Program) wireFacets() {
	cfg, srv := p.Config, p.Server
	pr, pt, t, cr, m := p.pr, p.p, p.t, p.cr, p.m
	tl, s, sl, pm, w, ax := p.tl, p.s, p.sl, p.pm, p.w, p.ax
	tm, sk, ap, pk, cx, pj := p.tm, p.sk, p.ap, p.pk, p.cx, p.pj
	sc, va, br, bd := p.sc, p.va, p.br, p.bd
	dl, gn, hk, sp, rn, ex, mh := p.dl, p.gn, p.hk, p.sp, p.rn, p.ex, p.mh
	ga, gw, ah, eh, pe := p.ga, p.gw, p.ah, p.eh, p.pe
	dr, su, au, bk, un, up := p.dr, p.su, p.au, p.bk, p.un, p.up
	sh, mg, dg, lh, mo := p.sh, p.mg, p.dg, p.lh, p.mo
	tj, rf, ps, gr, rd, fr, nw, di, lg := p.tj, p.rf, p.ps, p.gr, p.rd, p.fr, p.nw, p.di, p.lg
	// Voice mode holds the wake-word listener and the conversations that the speech server, slash commands, doctor and status share.
	p.vo = speechvoice.New(sp, cfg, pr, ap)
	vo := p.vo

	msgraphdoctor.Register(dr, gr)
	msgraphstatus.Register(su, gr)
	msgraphsecurity.Register(au, gr)
	msgraphmonitoring.Register(mo, cfg, gr)
	msgraphbackup.Register(bk)
	msgraphuninstall.Register(un, cfg, gr)

	pauseslash.Register(sl, ps, cfg)
	serverslash.Register(sl, srv)
	pauseserver.Register(srv, cfg, ps)
	pausestatus.Register(su, ps)
	pausedoctor.Register(dr, ps)
	pausemonitoring.Register(mo, ps)
	pausebackup.Register(bk)
	pausesecurity.Register(au, ga)

	setupserver.Register(srv, cfg, fr)
	setupslash.Register(sl, fr)
	setupdoctor.Register(dr, fr)
	setupstatus.Register(su, fr)
	setupbackup.Register(bk)

	languagessetup.Register(fr, lh)
	auxiliarysetup.Register(fr, ax)
	speechsetup.Register(fr, sp)
	terminalsetup.Register(fr, tm)
	toolssetup.Register(fr, tl)
	gatewaysetup.Register(fr, gw)
	// /chatapps turns chat apps on and off, reconnects and fixes them through the verbs GatewayService serves, and a fix installs the
	// program a chat app needs through the package host.
	gatewaysetupslash.Register(sl, gatewaysetupserver.Register(srv, cfg, fr, gw, ga, ex, pk), gatewayserver.Register(srv, cfg, gw, pk))
	migratesetup.Register(fr, mg)
	memorysetup.Register(fr)
	contextssetup.Register(fr)
	checkpointssetup.Register(fr)
	skillssetup.Register(fr, &sk.Registry)

	referencesserver.Register(srv, cfg, rf, s)
	referencesdoctor.Register(dr, rf)
	referencesstatus.Register(su, rf)
	referencessecurity.Register(au, gw)
	referencesmonitoring.Register(mo, rf)

	trajectoriesslash.Register(sl, trajectoriesserver.Register(srv, cfg, tj))
	trajectoriesdoctor.Register(dr, tj)
	trajectoriesstatus.Register(su, tj)
	trajectoriessecurity.Register(au)
	trajectoriesbackup.Register(bk)
	trajectoriesuninstall.Register(un)
	trajectoriesmonitoring.Register(mo, tj)

	languagesserver.Register(srv, cfg, lh)
	languagesslash.Register(sl, cfg, lh, s)
	languagesdoctor.Register(dr, lh)
	languagesstatus.Register(su, lh)
	languagessecurity.Register(au, lh)
	languagesbackup.Register(bk)
	languagesprompt.Register(pm, lh)
	gatewayprompt.Register(pm, gw)

	redactdoctor.Register(dr, rd)
	redactstatus.Register(su, rd)

	monitoringslash.Register(sl, mo, srv)
	monitoringserver.Register(srv, cfg, mo)
	monitoringdoctor.Register(dr, mo)
	monitoringstatus.Register(su, mo)
	monitoringsecurity.Register(au, mo)
	monitoringbackup.Register(bk)

	servermonitoring.Register(mo, srv)
	runnermonitoring.Register(mo, rn)
	gatewaymonitoring.Register(mo, cfg, gw)
	logsmonitoring.Register(mo, lg)
	updatemonitoring.Register(mo, up)
	backupmonitoring.Register(mo, bk)
	securitymonitoring.Register(mo, cfg, au)
	terminalmonitoring.Register(mo, cfg, tm)
	approvalsmonitoring.Register(mo, ap)
	profilemonitoring.Register(mo, cfg)
	peersmonitoring.Register(mo, cfg, pe)
	extensionsmonitoring.Register(mo, cfg, ex)
	sessionsmonitoring.Register(mo, cfg, s)
	memorymonitoring.Register(mo, cfg, mh)
	skillsmonitoring.Register(mo, cfg, sk)
	botdesktopmonitoring.Register(mo, cfg, bd)
	debugmonitoring.Register(mo, dg)
	powermonitoring.Register(mo, cfg)
	powerstatus.Register(su)
	powerdoctor.Register(dr)
	toolsmonitoring.Register(mo, tl)
	auxiliarymonitoring.Register(mo, ax)

	dv := doctorserver.Register(srv, cfg, dr)
	// A client in this process waits for its doctor ask stream to be recorded before its first doctor call.
	p.awaitDoctor = dv.Await
	doctorslash.Register(sl, dv)

	configdoctor.Register(dr)
	profiledoctor.Register(dr, pr)
	remotedoctor.Register(dr, p.rm)
	sessionsdoctor.Register(dr, s)
	toolsdoctor.Register(dr, tl)
	terminaldoctor.Register(dr, tm)
	networkdoctor.Register(dr, nw, &pt.Registry)
	packagesdoctor.Register(dr, pk)
	gatewaydoctor.Register(dr, gw)
	runnerdoctor.Register(dr, rn)
	auxiliarydoctor.Register(dr, ax, &pt.Registry)
	memorydoctor.Register(dr, mh)
	secretsdoctor.Register(dr, sc)
	vaultdoctor.Register(dr, va)
	speechdoctor.Register(dr, sp, vo)
	webdoctor.Register(dr, w)
	generationdoctor.Register(dr, gn)
	extensionsdoctor.Register(dr, ex)
	projectsdoctor.Register(dr, pj)
	checkpointsdoctor.Register(dr)
	botdesktopdoctor.Register(dr, bd)
	delegationdoctor.Register(dr, dl)
	approvalsdoctor.Register(dr, ap)
	browserdoctor.Register(dr, br)
	serverdoctor.Register(dr, srv)

	securityserver.Register(srv, cfg, au)
	securityslash.Register(sl, cfg, au, ga, &s.Registry)
	securityapi.Register(ah, au)
	au.Telling(srv.Notices.Tell)
	s.OnStart(au.Start)
	securitydoctor.Register(dr, au)
	securitystatus.Register(su, au)

	configsecurity.Register(au)
	serversecurity.Register(au)
	remotesecurity.Register(au, p.rm)
	apisecurity.Register(au)
	accesssecurity.Register(au, ga)
	gatewaysecurity.Register(au, gw)
	approvalssecurity.Register(au, ap)
	terminalsecurity.Register(au)
	toolssecurity.Register(au, tl)
	providersecurity.Register(au, &pt.Registry)
	packagessecurity.Register(au, pk)
	runnersecurity.Register(au)
	vaultsecurity.Register(au, va)
	browsersecurity.Register(au)
	extensionssecurity.Register(au, ex, &sk.Registry)
	skillssecurity.Register(au, &sk.Registry)
	peerssecurity.Register(au, pe)

	// A client in this process waits for its status ask stream to be recorded before its first status call.
	p.awaitStatus = statusserver.Register(srv, cfg, su)
	statusslash.Register(sl, su)
	// Report this process's status to the address the hosting deployment set, as a service stopped first at shutdown.
	statusReporter := statusreport.Register(su, cfg, srv, gw, pr)
	statusrunner.Register(rn, statusReporter)
	// Send the last status report the moment this process begins to stop, before teardown reaches the report service.
	stopStatusAfter := context.AfterFunc(p.ctx, statusReporter.Stop)
	p.stopStatus = func() {
		stopStatusAfter()
		statusReporter.Stop()
	}
	// The idle watcher of a serving process tells the status reporter goodbye before it suspends this machine.
	p.reporter = statusReporter

	profilesTold := profilestatus.Register(su, pr)
	serverstatus.Register(su, srv, cfg)
	remotestatus.Register(su, p.rm)
	// /server answers with the server section of the status report and runs what RemoteService does.
	remoteslash.Register(&sl.Registry, remoteserver.Register(srv, cfg, p.rm), su)
	configstatus.Register(su)
	// /runs answers with the unattended runs the runner reports and stops runs and resends, drops or revives their deliveries.
	runnerslash.Viewing(sl, rn, runnerstatus.Register(su, rn))
	sessionsTold := sessionsstatus.Register(su, s)
	gatewaystatus.Register(su, gw)
	terminalstatus.Register(su, tm)
	networkstatus.Register(su, nw)
	toolsstatus.Register(su, tl)
	webstatus.Register(su, w)
	packagesstatus.Register(su, pk)
	// /programs runs every operation PackageService runs, through the same verbs.
	packagesslash.Register(&sl.Registry, cfg, pk)
	skillsstatus.Register(su, sk)
	memorystatus.Register(su, mh)
	auxiliarystatus.Register(su, ax)
	delegationstatus.Register(su, dl)
	generationstatus.Register(su, gn)
	approvalsstatus.Register(su, ap)
	// /secrets answers with the secret stores this feature reports and runs what SecretService does.
	secretsslash.Register(&sl.Registry, secretsserver.Register(srv, cfg, sc), secretsstatus.Register(su, sc))
	browserstatus.Register(su, br)
	botdesktopstatus.Register(su, bd)
	// /desktop says the state of the agent desktop and runs every verb its usage names with what DesktopService does.
	botdesktopslash.Register(&sl.Registry, botdesktopserver.Register(srv, cfg, bd))
	// /vault answers with the vault state this feature reports and runs what VaultService does.
	vaultslash.Register(&sl.Registry, vaultserver.Register(srv, cfg, va), vaultstatus.Register(su, va))
	speechstatus.Register(su, sp, vo)
	extensionsstatus.Register(su, ex)
	hooksstatus.Register(su, hk)
	projectsstatus.Register(su, pj)
	contextsstatus.Register(su, cx)
	apistatus.Register(su, ah)
	acpstatus.Register(su)
	accessstatus.Register(su, ga)

	logsstatus.Register(su, lg)
	lg.Naming(logsstatus.Named(su))
	lg.Outliving(func() bool { return terminal.Outliving(cfg) })
	lg.Knowing(status.Logged)
	srv.Notices.Masking(lg.Hide)
	logsslash.Register(sl, logsserver.Register(srv, cfg, lg))
	logsdoctor.Register(dr, lg)
	logssecurity.Register(au, lg)
	logsbackup.Register(bk)

	// Let the public debug summary name the chat apps and toolsets icebath ships and count the rest.
	dg.Summarizing(gw, tl)
	debugserver.Register(srv, cfg, dg)
	debugslash.Register(sl, dg)
	debugstatus.Register(su, dg)

	diagnosticsserver.Register(srv, di)
	diagnosticsslash.Register(sl, di)
	diagnosticsstatus.Register(su, di)
	diagnosticsdoctor.Register(dr, di)
	diagnosticsbackup.Register(bk)
	diagnosticsuninstall.Register(un, di)

	uninstallserver.Register(srv, un)
	uninstallslash.Register(sl, un)
	uninstalldoctor.Register(dr, un)
	uninstallstatus.Register(su, un)
	uninstallbackup.Register(bk)

	p.others = installuninstall.Register(un, tm)
	terminaluninstall.Register(un, tm)
	profileuninstall.Register(un)
	vaultuninstall.Register(un, va)
	botdesktopuninstall.Register(un)
	packagesuninstall.Register(un, pk)
	gatewayuninstall.Register(un)
	documentuninstall.Register(un)
	backupuninstall.Register(un, bk)
	sessionsuninstall.Register(un)

	updateslash.Register(sl, updateserver.Register(srv, cfg, up))
	updatedoctor.Register(dr, up)
	updatestatus.Register(su, up)
	updatesecurity.Register(au)
	updatebackup.Register(bk)
	updateuninstall.Register(un)

	installstatus.Register(su)
	installdoctor.Register(dr)
	p.daemon = install.NewDaemon(cfg.Dir())
	daemon := p.daemon
	// A restart of this server through its service marks the stop as a planned restart, so chats hear icebath is restarting.
	daemon.Restarting(rn.Restarting)
	// An update restarts this server under a scheduled task through the daemon, which leaves the restart mark the task's launcher reads.
	up.Tasking(daemon.Restart)
	// Every service definition the daemon writes lets the server stop as long as a stop of this server needs.
	daemon.Needs(p.di.Needed)
	// An update rewrites the service definitions of this settings folder through the daemon, with that stop budget.
	up.Defining(daemon)
	// /service stop and restart refuse while this server has the work a restart of it waits for, such as a background delegation.
	daemon.Holding(func() string {
		if why := p.pr.Busy(); why != "" {
			return why
		}
		return p.pr.Awaited()
	})
	installserver.Register(srv, daemon, cfg)
	installslash.Register(sl, srv, daemon, cfg)
	installsetup.Register(fr, srv, daemon)
	installstatus.RegisterDaemon(su, daemon)
	installdoctor.RegisterDaemon(dr, daemon)

	shellpathslash.Register(sl, sh)
	shellpathserver.Register(srv, sh)
	shellpathdoctor.Register(dr, sh)
	shellpathstatus.Register(su, sh)
	shellpathsecurity.Register(au, sh)
	shellpathbackup.Register(bk)

	migrateslash.Register(sl, migrateserver.Register(srv, cfg, mg))
	migratedoctor.Register(dr, mg)
	migratestatus.Register(su, mg)
	migratesecurity.Register(au)
	migratebackup.Register(bk)
	migrateuninstall.Register(un)

	configmigrate.Register(mg, credentials.Lifecycle{Providers: &pt.Registry, Credentials: &cr.Registry})
	providermigrate.Register(mg, &pt.Registry, &cr.Registry)
	memorymigrate.Register(mg)
	approvalsmigrate.Register(mg, ap)
	accessmigrate.Register(mg, ga)
	// Provide transport registry so session migration drops obsolete provider compaction checkpoints.
	sessionsmigrate.Register(mg, s, &t.Registry)
	speechmigrate.Register(mg, &sp.Registry)

	memoryserver.Register(srv, cfg, mh)
	memoryslash.Register(sl, mh)
	// Choosing a memory service installs its program, and memory status reports whether the memory tool is offered.
	mh.Programs(pk)
	mh.Tooling(&tl.Registry)
	runnerserver.Register(srv, cfg, rn)
	runnerslash.Register(sl, cfg, rn, srv, ga, &s.Registry)
	// SignInProxyService and /signin-proxy turn the sign-in proxy on and off, and start its service again when /services stopped it.
	proxyslash.Register(sl, proxyserver.Register(srv, cfg, p.px, rn), p.px)
	proxystatus.Register(su, p.px)
	proxydoctor.Register(dr, p.px)
	serverserver.Register(srv)
	servermachine.Register(srv)
	accessserver.Register(srv, cfg, ga)
	accessslash.Register(sl, cfg, ga, &s.Registry)
	gatewayslash.Register(sl, gw)
	apiserver.Register(srv, ah)
	acpserver.Register(srv, eh)
	acpdoctor.Register(dr, eh)

	peersslash.Register(sl, peersserver.Register(srv, cfg, pe))
	peersdoctor.Register(dr, pe)
	peersstatus.Register(su, pe)

	backupslash.Register(sl, backupserver.Register(srv, cfg, bk))
	configbackup.Register(bk)
	profilebackup.Register(bk)
	runnerbackup.Register(bk)
	vaultbackup.Register(bk)
	memorybackup.Register(bk)
	projectsbackup.Register(bk)
	worktreesbackup.Register(bk)
	checkpointsbackup.Register(bk)
	packagesbackup.Register(bk)
	skillsbackup.Register(bk)
	extensionsbackup.Register(bk)
	gatewaybackup.Register(bk, cfg, gw)
	accessbackup.Register(bk)
	mediacachebackup.Register(bk)
	terminalbackup.Register(bk)
	botdesktopbackup.Register(bk)
	apibackup.Register(bk)
	remotebackup.Register(bk)
	hooksbackup.Register(bk)
	generationbackup.Register(bk)
	sessionsbackup.Register(bk, s)
	speechbackup.Register(bk)
	backupdoctor.Register(dr, bk)
	backupstatus.Register(su, bk)
	backupsecurity.Register(au, bk)

	// Profile descriptions are generated by the profile describer helper task with the caller's helper settings.
	profileserver.Register(srv, pr, profiledescribe.New(pr, &ax.Registry, &pt.Registry, &t.Registry, &cr.Registry))
	// /profiles answers with what the profiles host reports about the profiles.
	profileslash.Register(sl, pr, profilesTold)
	// Register config check dependencies for tool paths and configured-but-disabled chat apps. /settings searches and checks the
	// settings with the verbs ConfigService answers with.
	configslash.Register(&sl.Registry, configserver.Register(srv, cfg, &pt.Registry,
		credentials.Lifecycle{Providers: &pt.Registry, Credentials: &cr.Registry}, gw, tl))

	providers := providerserver.Register(srv, cfg, pt, t, cr, m)
	ah.Listing(providers)
	// /providers answers with the providers and accounts this feature reports, and makes its changes through the provider verbs.
	providerslash.Register(&sl.Registry, providerstatus.Register(su, providers, pt, cr, m), providerserver.NewVerbs(providers))
	providerdoctor.Register(dr, providers, pt, cr, m)
	// Backups keep the key files sign-ins keep for provider accounts.
	providerbackup.Register(bk)
	modelsdoctor.Register(dr, m)
	modelsstatus.Register(su, m)
	modelsmonitoring.Register(mo, m)
	// Telling hands the models host where its startup check of retired configured models tells, and Start runs the check.
	m.Telling(p.ctx, cfg, srv.Notices.Tell)

	// Provide transport registry so session imports drop obsolete provider compaction checkpoints. The worktrees host makes the worktree a
	// new session asks for, and says which worktree of its own a session works in.
	storage := sessionsserver.Register(srv, cfg, s, pm, &tl.Registry, &t.Registry, tm, p.wt)
	// The agent starts, branches and deletes sessions for a first message, a run and its slash commands through the session service.
	s.Serving(storage.Service())
	// /storage ends with what the sessions host reports about itself, and runs its commands and /search on the session service.
	sessionsslash.Register(sl, cfg, s, &tl.Registry, sessionsTold, storage)
	slashserver.Register(srv, cfg, sl)
	// The doctor names every slash command, and every name of one, the registry leaves out.
	slashdoctor.Register(dr, sl)
	// The tool service reads the files a stored tool result names from the session store and, for a sandbox's own files, the terminal.
	toolsserver.Register(srv, cfg, tl, s, tm)
	toolsslash.Register(sl, tl)
	promptserver.Register(srv, cfg, pm)
	promptslash.Register(&sl.Registry, pm)
	promptstatus.Register(su, pm)
	promptmonitoring.Register(mo, pm)
	terminalserver.Register(srv, cfg, tm)
	terminalslash.Register(&sl.Registry, tm)
	approvalsserver.Register(srv, ap, cfg, s, tm, &tl.Registry)
	// The self-protection guard refuses an agent command that calls a procedure the server holds to the user's own standing.
	ap.Routes(srv.Guarding)
	packagesserver.Register(srv, cfg, pk)
	speechserver.Register(srv, cfg, sp, pr, ap, vo)
	speechserver.RegisterVoice(srv, cfg, vo)
	// The gateway answers /voice sent from a chat app, where it manages voice replies and voice rooms.
	speechslash.Register(&sl.Registry, sp, gw, vo)
	extensionsslash.Register(sl, extensionsserver.Register(srv, cfg, ex, dr, dv))
}

type trajectoriesProfileAdapter struct {
	trajectories *trajectories.Trajectories
}

func (trajectoriesProfileAdapter) Delete(string) error {
	return nil
}

func (a trajectoriesProfileAdapter) Holds(profileName string) string {
	return a.trajectories.Holds(profileName)
}
