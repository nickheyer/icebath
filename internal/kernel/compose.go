package kernel

import (
	"context"
	"errors"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/acp"
	acpserver "github.com/nickheyer/icebath/v2/internal/acp/server"
	acpstatus "github.com/nickheyer/icebath/v2/internal/acp/status"
	"github.com/nickheyer/icebath/v2/internal/api"
	apibackup "github.com/nickheyer/icebath/v2/internal/api/backup"
	apisecurity "github.com/nickheyer/icebath/v2/internal/api/security"
	apiserver "github.com/nickheyer/icebath/v2/internal/api/server"
	apistatus "github.com/nickheyer/icebath/v2/internal/api/status"
	appbackup "github.com/nickheyer/icebath/v2/internal/app/backup"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	appserver "github.com/nickheyer/icebath/v2/internal/app/server"
	appuninstall "github.com/nickheyer/icebath/v2/internal/app/uninstall"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalscli "github.com/nickheyer/icebath/v2/internal/approvals/cli"
	approvalsdoctor "github.com/nickheyer/icebath/v2/internal/approvals/doctor"
	approvalsmigrate "github.com/nickheyer/icebath/v2/internal/approvals/migrate"
	approvalsmonitoring "github.com/nickheyer/icebath/v2/internal/approvals/monitoring"
	approvalssecurity "github.com/nickheyer/icebath/v2/internal/approvals/security"
	approvalsserver "github.com/nickheyer/icebath/v2/internal/approvals/server"
	approvalsstatus "github.com/nickheyer/icebath/v2/internal/approvals/status"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliarydoctor "github.com/nickheyer/icebath/v2/internal/auxiliary/doctor"
	auxiliaryextensions "github.com/nickheyer/icebath/v2/internal/auxiliary/extensions"
	auxiliarymonitoring "github.com/nickheyer/icebath/v2/internal/auxiliary/monitoring"
	auxiliarysetup "github.com/nickheyer/icebath/v2/internal/auxiliary/setup"
	auxiliarystatus "github.com/nickheyer/icebath/v2/internal/auxiliary/status"
	"github.com/nickheyer/icebath/v2/internal/backup"
	backupdoctor "github.com/nickheyer/icebath/v2/internal/backup/doctor"
	backupmonitoring "github.com/nickheyer/icebath/v2/internal/backup/monitoring"
	backuprunner "github.com/nickheyer/icebath/v2/internal/backup/runner"
	backupsecurity "github.com/nickheyer/icebath/v2/internal/backup/security"
	backupserver "github.com/nickheyer/icebath/v2/internal/backup/server"
	backupslash "github.com/nickheyer/icebath/v2/internal/backup/slash"
	backupstatus "github.com/nickheyer/icebath/v2/internal/backup/status"
	backupuninstall "github.com/nickheyer/icebath/v2/internal/backup/uninstall"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	botdesktopbackup "github.com/nickheyer/icebath/v2/internal/botdesktop/backup"
	botdesktopdoctor "github.com/nickheyer/icebath/v2/internal/botdesktop/doctor"
	botdesktopmonitoring "github.com/nickheyer/icebath/v2/internal/botdesktop/monitoring"
	botdesktopserver "github.com/nickheyer/icebath/v2/internal/botdesktop/server"
	botdesktopstatus "github.com/nickheyer/icebath/v2/internal/botdesktop/status"
	botdesktopuninstall "github.com/nickheyer/icebath/v2/internal/botdesktop/uninstall"
	"github.com/nickheyer/icebath/v2/internal/browser"
	browserdoctor "github.com/nickheyer/icebath/v2/internal/browser/doctor"
	browsersecurity "github.com/nickheyer/icebath/v2/internal/browser/security"
	browserstatus "github.com/nickheyer/icebath/v2/internal/browser/status"
	checkpointsbackup "github.com/nickheyer/icebath/v2/internal/checkpoints/backup"
	checkpointsdoctor "github.com/nickheyer/icebath/v2/internal/checkpoints/doctor"
	checkpointssetup "github.com/nickheyer/icebath/v2/internal/checkpoints/setup"
	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	configbackup "github.com/nickheyer/icebath/v2/internal/config/backup"
	configcli "github.com/nickheyer/icebath/v2/internal/config/cli"
	configdoctor "github.com/nickheyer/icebath/v2/internal/config/doctor"
	configmigrate "github.com/nickheyer/icebath/v2/internal/config/migrate"
	configsecurity "github.com/nickheyer/icebath/v2/internal/config/security"
	configserver "github.com/nickheyer/icebath/v2/internal/config/server"
	configstatus "github.com/nickheyer/icebath/v2/internal/config/status"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsrunner "github.com/nickheyer/icebath/v2/internal/contexts/runner"
	contextssetup "github.com/nickheyer/icebath/v2/internal/contexts/setup"
	contextsstatus "github.com/nickheyer/icebath/v2/internal/contexts/status"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	credentialsconfig "github.com/nickheyer/icebath/v2/internal/credentials/config"
	"github.com/nickheyer/icebath/v2/internal/debug"
	debugmonitoring "github.com/nickheyer/icebath/v2/internal/debug/monitoring"
	debugrunner "github.com/nickheyer/icebath/v2/internal/debug/runner"
	debugserver "github.com/nickheyer/icebath/v2/internal/debug/server"
	debugslash "github.com/nickheyer/icebath/v2/internal/debug/slash"
	debugstatus "github.com/nickheyer/icebath/v2/internal/debug/status"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationdoctor "github.com/nickheyer/icebath/v2/internal/delegation/doctor"
	delegationstatus "github.com/nickheyer/icebath/v2/internal/delegation/status"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsbackup "github.com/nickheyer/icebath/v2/internal/diagnostics/backup"
	diagnosticsdoctor "github.com/nickheyer/icebath/v2/internal/diagnostics/doctor"
	diagnosticsslash "github.com/nickheyer/icebath/v2/internal/diagnostics/slash"
	diagnosticsstatus "github.com/nickheyer/icebath/v2/internal/diagnostics/status"
	diagnosticsuninstall "github.com/nickheyer/icebath/v2/internal/diagnostics/uninstall"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	doctorslash "github.com/nickheyer/icebath/v2/internal/doctor/slash"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsbackup "github.com/nickheyer/icebath/v2/internal/extensions/backup"
	extensionscli "github.com/nickheyer/icebath/v2/internal/extensions/cli"
	extensionsdoctor "github.com/nickheyer/icebath/v2/internal/extensions/doctor"
	extensionsmonitoring "github.com/nickheyer/icebath/v2/internal/extensions/monitoring"
	extensionspause "github.com/nickheyer/icebath/v2/internal/extensions/pause"
	extensionssecurity "github.com/nickheyer/icebath/v2/internal/extensions/security"
	extensionsserver "github.com/nickheyer/icebath/v2/internal/extensions/server"
	extensionsslash "github.com/nickheyer/icebath/v2/internal/extensions/slash"
	extensionsstatus "github.com/nickheyer/icebath/v2/internal/extensions/status"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessbackup "github.com/nickheyer/icebath/v2/internal/gateway/access/backup"
	accessmigrate "github.com/nickheyer/icebath/v2/internal/gateway/access/migrate"
	accesssecurity "github.com/nickheyer/icebath/v2/internal/gateway/access/security"
	accessserver "github.com/nickheyer/icebath/v2/internal/gateway/access/server"
	accessslash "github.com/nickheyer/icebath/v2/internal/gateway/access/slash"
	accessstatus "github.com/nickheyer/icebath/v2/internal/gateway/access/status"
	gatewaybackup "github.com/nickheyer/icebath/v2/internal/gateway/backup"
	gatewaydoctor "github.com/nickheyer/icebath/v2/internal/gateway/doctor"
	gatewayextensions "github.com/nickheyer/icebath/v2/internal/gateway/extensions"
	gatewaymonitoring "github.com/nickheyer/icebath/v2/internal/gateway/monitoring"
	gatewaypause "github.com/nickheyer/icebath/v2/internal/gateway/pause"
	gatewaysecurity "github.com/nickheyer/icebath/v2/internal/gateway/security"
	gatewayserver "github.com/nickheyer/icebath/v2/internal/gateway/server"
	gatewaysetup "github.com/nickheyer/icebath/v2/internal/gateway/setup"
	gatewayslash "github.com/nickheyer/icebath/v2/internal/gateway/slash"
	gatewaystatus "github.com/nickheyer/icebath/v2/internal/gateway/status"
	gatewayuninstall "github.com/nickheyer/icebath/v2/internal/gateway/uninstall"
	"github.com/nickheyer/icebath/v2/internal/generation"
	generationbackup "github.com/nickheyer/icebath/v2/internal/generation/backup"
	generationdoctor "github.com/nickheyer/icebath/v2/internal/generation/doctor"
	generationstatus "github.com/nickheyer/icebath/v2/internal/generation/status"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	hooksbackup "github.com/nickheyer/icebath/v2/internal/hooks/backup"
	hooksstatus "github.com/nickheyer/icebath/v2/internal/hooks/status"
	installdoctor "github.com/nickheyer/icebath/v2/internal/install/doctor"
	installstatus "github.com/nickheyer/icebath/v2/internal/install/status"
	installuninstall "github.com/nickheyer/icebath/v2/internal/install/uninstall"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesbackup "github.com/nickheyer/icebath/v2/internal/languages/backup"
	languagesdoctor "github.com/nickheyer/icebath/v2/internal/languages/doctor"
	languagesprompt "github.com/nickheyer/icebath/v2/internal/languages/prompt"
	languagessecurity "github.com/nickheyer/icebath/v2/internal/languages/security"
	languagesserver "github.com/nickheyer/icebath/v2/internal/languages/server"
	languagessetup "github.com/nickheyer/icebath/v2/internal/languages/setup"
	languagesslash "github.com/nickheyer/icebath/v2/internal/languages/slash"
	languagesstatus "github.com/nickheyer/icebath/v2/internal/languages/status"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	logsbackup "github.com/nickheyer/icebath/v2/internal/logs/backup"
	logsdoctor "github.com/nickheyer/icebath/v2/internal/logs/doctor"
	logsmonitoring "github.com/nickheyer/icebath/v2/internal/logs/monitoring"
	logssecurity "github.com/nickheyer/icebath/v2/internal/logs/security"
	logsserver "github.com/nickheyer/icebath/v2/internal/logs/server"
	logsslash "github.com/nickheyer/icebath/v2/internal/logs/slash"
	logsstatus "github.com/nickheyer/icebath/v2/internal/logs/status"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mediacachebackup "github.com/nickheyer/icebath/v2/internal/mediacache/backup"
	mediacacheconfig "github.com/nickheyer/icebath/v2/internal/mediacache/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryauxiliary "github.com/nickheyer/icebath/v2/internal/memory/auxiliary"
	memorybackup "github.com/nickheyer/icebath/v2/internal/memory/backup"
	memorydoctor "github.com/nickheyer/icebath/v2/internal/memory/doctor"
	memorymigrate "github.com/nickheyer/icebath/v2/internal/memory/migrate"
	memorymonitoring "github.com/nickheyer/icebath/v2/internal/memory/monitoring"
	memoryserver "github.com/nickheyer/icebath/v2/internal/memory/server"
	memorysetup "github.com/nickheyer/icebath/v2/internal/memory/setup"
	memoryslash "github.com/nickheyer/icebath/v2/internal/memory/slash"
	memorystatus "github.com/nickheyer/icebath/v2/internal/memory/status"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	migratebackup "github.com/nickheyer/icebath/v2/internal/migrate/backup"
	migratedoctor "github.com/nickheyer/icebath/v2/internal/migrate/doctor"
	migratesecurity "github.com/nickheyer/icebath/v2/internal/migrate/security"
	migrateserver "github.com/nickheyer/icebath/v2/internal/migrate/server"
	migratesetup "github.com/nickheyer/icebath/v2/internal/migrate/setup"
	migrateslash "github.com/nickheyer/icebath/v2/internal/migrate/slash"
	migratestatus "github.com/nickheyer/icebath/v2/internal/migrate/status"
	migrateuninstall "github.com/nickheyer/icebath/v2/internal/migrate/uninstall"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsdoctor "github.com/nickheyer/icebath/v2/internal/models/doctor"
	modelsmonitoring "github.com/nickheyer/icebath/v2/internal/models/monitoring"
	modelsstatus "github.com/nickheyer/icebath/v2/internal/models/status"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringbackup "github.com/nickheyer/icebath/v2/internal/monitoring/backup"
	monitoringdoctor "github.com/nickheyer/icebath/v2/internal/monitoring/doctor"
	monitoringrunner "github.com/nickheyer/icebath/v2/internal/monitoring/runner"
	monitoringsecurity "github.com/nickheyer/icebath/v2/internal/monitoring/security"
	monitoringserver "github.com/nickheyer/icebath/v2/internal/monitoring/server"
	monitoringslash "github.com/nickheyer/icebath/v2/internal/monitoring/slash"
	monitoringstatus "github.com/nickheyer/icebath/v2/internal/monitoring/status"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	msgraphapi "github.com/nickheyer/icebath/v2/internal/msgraph/api"
	msgraphbackup "github.com/nickheyer/icebath/v2/internal/msgraph/backup"
	msgraphdoctor "github.com/nickheyer/icebath/v2/internal/msgraph/doctor"
	msgraphmonitoring "github.com/nickheyer/icebath/v2/internal/msgraph/monitoring"
	msgraphrunner "github.com/nickheyer/icebath/v2/internal/msgraph/runner"
	msgraphsecurity "github.com/nickheyer/icebath/v2/internal/msgraph/security"
	msgraphstatus "github.com/nickheyer/icebath/v2/internal/msgraph/status"
	msgraphuninstall "github.com/nickheyer/icebath/v2/internal/msgraph/uninstall"
	"github.com/nickheyer/icebath/v2/internal/network"
	networkdoctor "github.com/nickheyer/icebath/v2/internal/network/doctor"
	networkstatus "github.com/nickheyer/icebath/v2/internal/network/status"
	networkterminal "github.com/nickheyer/icebath/v2/internal/network/terminal"
	osvconfig "github.com/nickheyer/icebath/v2/internal/osv/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	packagesbackup "github.com/nickheyer/icebath/v2/internal/packages/backup"
	packagescli "github.com/nickheyer/icebath/v2/internal/packages/cli"
	packagesdoctor "github.com/nickheyer/icebath/v2/internal/packages/doctor"
	packagesrunner "github.com/nickheyer/icebath/v2/internal/packages/runner"
	packagessecurity "github.com/nickheyer/icebath/v2/internal/packages/security"
	packagesserver "github.com/nickheyer/icebath/v2/internal/packages/server"
	packagesstatus "github.com/nickheyer/icebath/v2/internal/packages/status"
	packagesuninstall "github.com/nickheyer/icebath/v2/internal/packages/uninstall"
	"github.com/nickheyer/icebath/v2/internal/pause"
	pausebackup "github.com/nickheyer/icebath/v2/internal/pause/backup"
	pausedoctor "github.com/nickheyer/icebath/v2/internal/pause/doctor"
	pausemonitoring "github.com/nickheyer/icebath/v2/internal/pause/monitoring"
	pauserunner "github.com/nickheyer/icebath/v2/internal/pause/runner"
	pausesecurity "github.com/nickheyer/icebath/v2/internal/pause/security"
	pauseserver "github.com/nickheyer/icebath/v2/internal/pause/server"
	pauseslash "github.com/nickheyer/icebath/v2/internal/pause/slash"
	pausestatus "github.com/nickheyer/icebath/v2/internal/pause/status"
	"github.com/nickheyer/icebath/v2/internal/peers"
	peersdoctor "github.com/nickheyer/icebath/v2/internal/peers/doctor"
	peersmonitoring "github.com/nickheyer/icebath/v2/internal/peers/monitoring"
	peerssecurity "github.com/nickheyer/icebath/v2/internal/peers/security"
	peersserver "github.com/nickheyer/icebath/v2/internal/peers/server"
	peersslash "github.com/nickheyer/icebath/v2/internal/peers/slash"
	peersstatus "github.com/nickheyer/icebath/v2/internal/peers/status"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults"
	powerconfig "github.com/nickheyer/icebath/v2/internal/power/config"
	powerdoctor "github.com/nickheyer/icebath/v2/internal/power/doctor"
	powermonitoring "github.com/nickheyer/icebath/v2/internal/power/monitoring"
	powerstatus "github.com/nickheyer/icebath/v2/internal/power/status"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profilebackup "github.com/nickheyer/icebath/v2/internal/profile/backup"
	profilecli "github.com/nickheyer/icebath/v2/internal/profile/cli"
	profiledoctor "github.com/nickheyer/icebath/v2/internal/profile/doctor"
	profilemonitoring "github.com/nickheyer/icebath/v2/internal/profile/monitoring"
	profileserver "github.com/nickheyer/icebath/v2/internal/profile/server"
	profileslash "github.com/nickheyer/icebath/v2/internal/profile/slash"
	profilestatus "github.com/nickheyer/icebath/v2/internal/profile/status"
	profileuninstall "github.com/nickheyer/icebath/v2/internal/profile/uninstall"
	"github.com/nickheyer/icebath/v2/internal/projects"
	projectsbackup "github.com/nickheyer/icebath/v2/internal/projects/backup"
	projectsdoctor "github.com/nickheyer/icebath/v2/internal/projects/doctor"
	projectshooks "github.com/nickheyer/icebath/v2/internal/projects/hooks"
	projectsstatus "github.com/nickheyer/icebath/v2/internal/projects/status"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	promptcli "github.com/nickheyer/icebath/v2/internal/prompt/cli"
	promptmonitoring "github.com/nickheyer/icebath/v2/internal/prompt/monitoring"
	promptserver "github.com/nickheyer/icebath/v2/internal/prompt/server"
	promptstatus "github.com/nickheyer/icebath/v2/internal/prompt/status"
	promptcacheconfig "github.com/nickheyer/icebath/v2/internal/promptcache/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providercli "github.com/nickheyer/icebath/v2/internal/provider/cli"
	providerdoctor "github.com/nickheyer/icebath/v2/internal/provider/doctor"
	providermigrate "github.com/nickheyer/icebath/v2/internal/provider/migrate"
	providersecurity "github.com/nickheyer/icebath/v2/internal/provider/security"
	providerserver "github.com/nickheyer/icebath/v2/internal/provider/server"
	providerstatus "github.com/nickheyer/icebath/v2/internal/provider/status"
	"github.com/nickheyer/icebath/v2/internal/references"
	referencesdoctor "github.com/nickheyer/icebath/v2/internal/references/doctor"
	referencesmonitoring "github.com/nickheyer/icebath/v2/internal/references/monitoring"
	referencessecurity "github.com/nickheyer/icebath/v2/internal/references/security"
	referencesserver "github.com/nickheyer/icebath/v2/internal/references/server"
	referencesstatus "github.com/nickheyer/icebath/v2/internal/references/status"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerbackup "github.com/nickheyer/icebath/v2/internal/runner/backup"
	runnerdoctor "github.com/nickheyer/icebath/v2/internal/runner/doctor"
	runnermonitoring "github.com/nickheyer/icebath/v2/internal/runner/monitoring"
	runnerpause "github.com/nickheyer/icebath/v2/internal/runner/pause"
	runnersecurity "github.com/nickheyer/icebath/v2/internal/runner/security"
	runnerserver "github.com/nickheyer/icebath/v2/internal/runner/server"
	runnerslash "github.com/nickheyer/icebath/v2/internal/runner/slash"
	runnerstatus "github.com/nickheyer/icebath/v2/internal/runner/status"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	secretsdoctor "github.com/nickheyer/icebath/v2/internal/secrets/doctor"
	secretsserver "github.com/nickheyer/icebath/v2/internal/secrets/server"
	secretsstatus "github.com/nickheyer/icebath/v2/internal/secrets/status"
	"github.com/nickheyer/icebath/v2/internal/security"
	securityapi "github.com/nickheyer/icebath/v2/internal/security/api"
	securitydoctor "github.com/nickheyer/icebath/v2/internal/security/doctor"
	securitymonitoring "github.com/nickheyer/icebath/v2/internal/security/monitoring"
	securityserver "github.com/nickheyer/icebath/v2/internal/security/server"
	securityslash "github.com/nickheyer/icebath/v2/internal/security/slash"
	securitystatus "github.com/nickheyer/icebath/v2/internal/security/status"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverdoctor "github.com/nickheyer/icebath/v2/internal/server/doctor"
	servermonitoring "github.com/nickheyer/icebath/v2/internal/server/monitoring"
	serversecurity "github.com/nickheyer/icebath/v2/internal/server/security"
	serverserver "github.com/nickheyer/icebath/v2/internal/server/server"
	serverstatus "github.com/nickheyer/icebath/v2/internal/server/status"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsbackup "github.com/nickheyer/icebath/v2/internal/sessions/backup"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	sessionsdoctor "github.com/nickheyer/icebath/v2/internal/sessions/doctor"
	sessionsmigrate "github.com/nickheyer/icebath/v2/internal/sessions/migrate"
	sessionsmonitoring "github.com/nickheyer/icebath/v2/internal/sessions/monitoring"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	sessionsslash "github.com/nickheyer/icebath/v2/internal/sessions/slash"
	sessionsstatus "github.com/nickheyer/icebath/v2/internal/sessions/status"
	"github.com/nickheyer/icebath/v2/internal/setup"
	setupbackup "github.com/nickheyer/icebath/v2/internal/setup/backup"
	setupdoctor "github.com/nickheyer/icebath/v2/internal/setup/doctor"
	setupserver "github.com/nickheyer/icebath/v2/internal/setup/server"
	setupstatus "github.com/nickheyer/icebath/v2/internal/setup/status"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	shellpathbackup "github.com/nickheyer/icebath/v2/internal/shellpath/backup"
	shellpathdoctor "github.com/nickheyer/icebath/v2/internal/shellpath/doctor"
	shellpathsecurity "github.com/nickheyer/icebath/v2/internal/shellpath/security"
	shellpathserver "github.com/nickheyer/icebath/v2/internal/shellpath/server"
	shellpathslash "github.com/nickheyer/icebath/v2/internal/shellpath/slash"
	shellpathstatus "github.com/nickheyer/icebath/v2/internal/shellpath/status"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsbackup "github.com/nickheyer/icebath/v2/internal/skills/backup"
	skillsmonitoring "github.com/nickheyer/icebath/v2/internal/skills/monitoring"
	skillssecurity "github.com/nickheyer/icebath/v2/internal/skills/security"
	skillsstatus "github.com/nickheyer/icebath/v2/internal/skills/status"
	"github.com/nickheyer/icebath/v2/internal/slash"
	slashserver "github.com/nickheyer/icebath/v2/internal/slash/server"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechbackup "github.com/nickheyer/icebath/v2/internal/speech/backup"
	speechcli "github.com/nickheyer/icebath/v2/internal/speech/cli"
	speechdoctor "github.com/nickheyer/icebath/v2/internal/speech/doctor"
	speechmigrate "github.com/nickheyer/icebath/v2/internal/speech/migrate"
	speechserver "github.com/nickheyer/icebath/v2/internal/speech/server"
	speechsetup "github.com/nickheyer/icebath/v2/internal/speech/setup"
	speechstatus "github.com/nickheyer/icebath/v2/internal/speech/status"
	speechuninstall "github.com/nickheyer/icebath/v2/internal/speech/uninstall"
	"github.com/nickheyer/icebath/v2/internal/state"
	statebackup "github.com/nickheyer/icebath/v2/internal/state/backup"
	statecli "github.com/nickheyer/icebath/v2/internal/state/cli"
	statedoctor "github.com/nickheyer/icebath/v2/internal/state/doctor"
	statesecurity "github.com/nickheyer/icebath/v2/internal/state/security"
	statestatus "github.com/nickheyer/icebath/v2/internal/state/status"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusserver "github.com/nickheyer/icebath/v2/internal/status/server"
	statusslash "github.com/nickheyer/icebath/v2/internal/status/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalbackup "github.com/nickheyer/icebath/v2/internal/terminal/backup"
	terminalcli "github.com/nickheyer/icebath/v2/internal/terminal/cli"
	terminaldoctor "github.com/nickheyer/icebath/v2/internal/terminal/doctor"
	terminalmonitoring "github.com/nickheyer/icebath/v2/internal/terminal/monitoring"
	terminalsecurity "github.com/nickheyer/icebath/v2/internal/terminal/security"
	terminalserver "github.com/nickheyer/icebath/v2/internal/terminal/server"
	terminalsetup "github.com/nickheyer/icebath/v2/internal/terminal/setup"
	terminalstatus "github.com/nickheyer/icebath/v2/internal/terminal/status"
	terminaluninstall "github.com/nickheyer/icebath/v2/internal/terminal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	tokenizersbackup "github.com/nickheyer/icebath/v2/internal/tokenizers/backup"
	tokenizersdoctor "github.com/nickheyer/icebath/v2/internal/tokenizers/doctor"
	tokenizerspackages "github.com/nickheyer/icebath/v2/internal/tokenizers/packages"
	tokenizersstatus "github.com/nickheyer/icebath/v2/internal/tokenizers/status"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolscli "github.com/nickheyer/icebath/v2/internal/tools/cli"
	toolsdoctor "github.com/nickheyer/icebath/v2/internal/tools/doctor"
	documentuninstall "github.com/nickheyer/icebath/v2/internal/tools/document/uninstall"
	toolsmonitoring "github.com/nickheyer/icebath/v2/internal/tools/monitoring"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	redactdoctor "github.com/nickheyer/icebath/v2/internal/tools/redact/doctor"
	redactstatus "github.com/nickheyer/icebath/v2/internal/tools/redact/status"
	toolssecurity "github.com/nickheyer/icebath/v2/internal/tools/security"
	toolsserver "github.com/nickheyer/icebath/v2/internal/tools/server"
	toolssetup "github.com/nickheyer/icebath/v2/internal/tools/setup"
	toolsslash "github.com/nickheyer/icebath/v2/internal/tools/slash"
	toolsstatus "github.com/nickheyer/icebath/v2/internal/tools/status"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	trajectoriesauxiliary "github.com/nickheyer/icebath/v2/internal/trajectories/auxiliary"
	trajectoriesbackup "github.com/nickheyer/icebath/v2/internal/trajectories/backup"
	trajectoriesdoctor "github.com/nickheyer/icebath/v2/internal/trajectories/doctor"
	trajectoriesmonitoring "github.com/nickheyer/icebath/v2/internal/trajectories/monitoring"
	trajectoriesrunner "github.com/nickheyer/icebath/v2/internal/trajectories/runner"
	trajectoriessecurity "github.com/nickheyer/icebath/v2/internal/trajectories/security"
	trajectoriesserver "github.com/nickheyer/icebath/v2/internal/trajectories/server"
	trajectoriesslash "github.com/nickheyer/icebath/v2/internal/trajectories/slash"
	trajectoriesstatus "github.com/nickheyer/icebath/v2/internal/trajectories/status"
	trajectoriesuninstall "github.com/nickheyer/icebath/v2/internal/trajectories/uninstall"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	uninstallbackup "github.com/nickheyer/icebath/v2/internal/uninstall/backup"
	uninstalldoctor "github.com/nickheyer/icebath/v2/internal/uninstall/doctor"
	uninstallserver "github.com/nickheyer/icebath/v2/internal/uninstall/server"
	uninstallslash "github.com/nickheyer/icebath/v2/internal/uninstall/slash"
	uninstallstatus "github.com/nickheyer/icebath/v2/internal/uninstall/status"
	"github.com/nickheyer/icebath/v2/internal/update"
	updatebackup "github.com/nickheyer/icebath/v2/internal/update/backup"
	updatedoctor "github.com/nickheyer/icebath/v2/internal/update/doctor"
	updatemonitoring "github.com/nickheyer/icebath/v2/internal/update/monitoring"
	updatesecurity "github.com/nickheyer/icebath/v2/internal/update/security"
	updateserver "github.com/nickheyer/icebath/v2/internal/update/server"
	updateslash "github.com/nickheyer/icebath/v2/internal/update/slash"
	updatestatus "github.com/nickheyer/icebath/v2/internal/update/status"
	updateuninstall "github.com/nickheyer/icebath/v2/internal/update/uninstall"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultbackup "github.com/nickheyer/icebath/v2/internal/vault/backup"
	vaultcli "github.com/nickheyer/icebath/v2/internal/vault/cli"
	vaultdoctor "github.com/nickheyer/icebath/v2/internal/vault/doctor"
	vaultsecurity "github.com/nickheyer/icebath/v2/internal/vault/security"
	vaultserver "github.com/nickheyer/icebath/v2/internal/vault/server"
	vaultstatus "github.com/nickheyer/icebath/v2/internal/vault/status"
	vaultuninstall "github.com/nickheyer/icebath/v2/internal/vault/uninstall"
	"github.com/nickheyer/icebath/v2/internal/web"
	webdoctor "github.com/nickheyer/icebath/v2/internal/web/doctor"
	webstatus "github.com/nickheyer/icebath/v2/internal/web/status"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	worktreesbackup "github.com/nickheyer/icebath/v2/internal/worktrees/backup"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// ComposeHeadless constructs every core host, registers the headless facets for built-in plugins and optional modules, and wires
// cross-feature integrations without starting network listeners or opening stores. The result serves and runs commands with no frontend.
// A frontend adds its own facets afterwards and is passed to Start.
func ComposeHeadless(ctx context.Context, end context.CancelFunc, cfg *config.Config, mods ...Module) *Program {
	prog := &Program{ctx: ctx, end: end, Config: cfg, mods: mods}
	// Remote settings fetched and the image defaults seeded as the process starts take a progress lease from its startup watchdog
	cfg.Leasing(launch.StartupOf(ctx).Lease)
	prog.initCoreHosts()
	prog.wireRuntimeAndExtensions()
	prog.wireDiagnosticsAndLifecycle()

	regs := prog.buildRegistries()
	prog.Registries = regs
	defaults.Register(regs)
	for _, mod := range mods {
		if mod != nil {
			if err := mod.Register(regs); err != nil {
				panic(err)
			}
		}
	}
	prog.rd.Refresh()

	prog.wireFacets()
	prog.stopFn = func() error {
		return errors.Join(
			prog.up.Close(), prog.sh.Close(), prog.rn.Close(), prog.mh.Close(),
			prog.Server.Close(), prog.pr.Close(), prog.tl.Close(), prog.tm.Close(),
			prog.ex.Close(), prog.spills.Close(), prog.s.Close(), prog.va.Close(), prog.cr.Close(), prog.hk.Close(),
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
	// Config files keep the modes a package manager or container decides
	cfg.KeepModes(func() string { return profile.Settled(cfg).Kept })
	p.pr.Register(p.lg)
	p.st = state.New(cfg)
	p.pr.Register(p.st)
	p.Server = server.New(cfg)

	// A server keeps the terminal app's settings for remote windows, so the kernel registers their sections with or without a frontend
	appconfig.Register(cfg)
	p.c = cli.New()
	p.p = provider.New(cfg)
	cfg.Launching(p.p.Registry.LaunchEnv)
	p.si = providercli.New()
	p.si.Env(p.getenv)
	p.t = transport.New(cfg)
	p.t.Describe(&p.p.Registry)
	p.cr = credentials.New()
	p.cr.Keep(cfg)
	p.m = models.New(cfg, &p.p.Registry)
	p.cr.Know(p.m)
	// A keep-alive replay of the transport host reads and keeps what is known of its model, such as the least output it takes
	p.t.Know(p.m)
	// A provider of a named profile with no accounts of its own borrows the default profile's accounts through every profile's providers
	p.cr.Lend(&p.p.Registry)

	p.hk = hooks.New(cfg)
	p.hk.Register(hooks.Sites(slices.Concat(
		tools.Fires, sessions.Fires, auxiliary.Fires, approvals.Fires, terminal.Fires,
		skills.Fires, projectshooks.Fires, speech.Fires, credentials.Fires, gateway.Fires,
	)))
	p.cr.Hooking(p.hk)

	p.tl = tools.New(cfg, p.hk)
	p.s = sessions.New(cfg, p.hk)
	// Store work outside a request runs under the process context, which carries the startup watchdog
	p.s.Within(p.ctx)
	// A session store asks the profiles whether a profile still exists before it writes a record kept for that profile
	p.s.Profiling(p.pr.Exists)
	p.sl = slash.New()
	p.pm = prompt.New()
	p.w = web.New(cfg)
	p.ax = auxiliary.New(cfg, &p.p.Registry, p.m, p.hk)
	p.ax.Register(sessions.Titles{})
	p.pr.Register(p.ax)

	p.ap = approvals.New(cfg, p.ax, p.hk)
	p.tm = terminal.New(cfg, p.hk)
	// Commands never get the variables that providers, speech services and secret stores keep their keys, addresses and headers in
	p.tm.Managing(func(cfg *config.Config) []string {
		return slices.Concat(p.p.Registry.CredentialEnv(), p.sp.CredentialEnv(cfg), p.sc.CredentialEnv(cfg))
	})
	networkterminal.Register(p.tm)
	p.pr.Spawning(p.tm.ChildEnv)

	p.pk = packages.New(cfg)
	p.pk.Spawning(p.tm.ChildEnv)
	p.pk.Sudoing(p.tm.Sudo)
	p.sk = skills.New(cfg, &p.tl.Registry, p.pk, p.hk)
	// Provider key names a skill's child process never receives, which the skills guard raises reads of
	p.sk.ProviderKeys(func(cfg *config.Config) []string {
		passed := p.tm.Passthrough(cfg)
		return slices.DeleteFunc(p.p.Registry.CredentialEnv(), func(name string) bool { return passed[name] })
	})
	p.mc = mcp.New()
	p.cx = contexts.New(cfg, &p.tl.Registry)
	p.ln = launch.New(cfg)
	// Launch flags that take a value, which the approval policy rule reads past
	p.ap.SetLaunch(&p.ln.Registry)
}

func (p *Program) wireRuntimeAndExtensions() {
	cfg := p.Config
	p.wt = worktrees.New(cfg, p.s, p.tm)
	p.pr.Register(worktrees.Profiles{Worktrees: p.wt})
	p.pj = projects.New(cfg, p.s, p.tm)
	p.s.Placing(p.pj.Folder)
	// An import asks the projects whether the project of a session is one this computer keeps before it files the session under it
	p.s.Filing(p.pj.Filed)
	p.pj.Guarding(p.tl.Registry.Unreadable)
	projectshooks.Register(p.pj, p.hk)

	p.sc = secrets.New(cfg)
	// Store fetches run under the process context, which carries the startup watchdog
	p.sc.Within(p.ctx)
	p.scc = secretscli.New()
	p.ssc = sessionscli.New(p.launchSession)
	p.va = vault.New(cfg)
	p.pr.Register(p.sc)
	p.pr.Register(p.va)
	p.pr.Register(p.tm)
	p.pr.Register(p.s)
	p.s.OnRelease(p.tm.Release)
	p.s.OnRelease(p.sk.Release)
	p.s.OnRelease(p.va.Release)
	p.s.OnRelease(p.ap.Release)
	// The saved tool results that removed sessions pointed at go in the background, bound to the program, once no message names them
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
	p.rn.Notices(fsx.NewWatch(), fsx.NewNameWatch())
	p.pr.Register(p.rn)
	p.rn.Using(p.pr.Using)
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
				return "Another terminal is running a session for the profile " + name + ". Close it there, or wait for it to finish."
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
	// The chat apps forget the chats that route into sessions moved to another profile, which the store carried into that profile's namespace
	p.s.OnMoved(p.gw.Moved)
	p.rn.Register(p.gw)
	p.pr.Register(gateway.Profiles{Gateway: p.gw})
	p.rn.Screening(p.gw.Unsendable)
	p.ga.Listing(p.gw.Access)
	p.ga.Telling(p.Server.Notices.Tell)
	p.ga.Answering(p.gw.Tell)

	p.ah = api.New(cfg, p.rn, &p.s.Registry, &p.p.Registry, p.tm, p.tl, &p.sk.Registry, p.gw)
	p.rn.Register(p.ah)
	p.eh = acp.New(cfg, &p.s.Registry, &p.tl.Registry, &p.sl.Registry, p.tm)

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
	backuprunner.Register(p.rn, p.bk)
	packagesrunner.Register(p.rn, p.pk)

	p.un = uninstall.New(cfg, uninstallProfileAdapter{p.pr})
	p.up = update.New(cfg, p.pk, p.bk)
	p.up.Sudoing(p.tm.Sudo)
	p.sh = shellpath.New(cfg, p.pk)
	p.sh.Telling(p.Server.Notices.Tell)
	p.mg = migrate.New(cfg, p.pr, p.bk)
	p.mg.Telling(p.Server.Notices.Tell)

	p.un.Ending(p.end)
	p.di.Ending(p.end)
	p.di.Telling(func(_, text string) { p.Server.Notices.Tell("", text) })
	p.di.Shedding(p.shed)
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
	trajectoriesauxiliary.Register(p.ax)

	p.rf = references.New(cfg)
	p.ps = pause.New(cfg)
	pauserunner.Register(p.rn, p.ps)
	runnerpause.Register(p.ps, p.rn)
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
		p.Config, p.Server, p.c, p.pr, p.p, p.si, p.t, p.cr, p.m, p.tl, p.s, p.sl, p.pm, p.w,
		p.ax, p.tm, p.sk, p.mc, p.ap, p.pk, p.cx, p.ln, p.wt, p.pj, p.sc, p.scc, p.va, p.br,
		p.bd, p.dl, p.gn, p.hk, p.sp, p.rn, p.ex, p.mh, p.gw, p.ah, p.eh, p.pe, p.dr, p.su,
		p.au, p.bk, p.un, p.dg, p.lh, p.mo, p.mg, p.tj, p.tk, p.rf, p.ps, p.gr, p.rd, p.fr,
	)
}

func (p *Program) wireFacets() {
	cfg, srv, c := p.Config, p.Server, p.c
	pr, pt, si, t, cr, m := p.pr, p.p, p.si, p.t, p.cr, p.m
	tl, s, sl, pm, w, ax := p.tl, p.s, p.sl, p.pm, p.w, p.ax
	tm, sk, ap, pk, cx, pj := p.tm, p.sk, p.ap, p.pk, p.cx, p.pj
	sc, scc, va, br, bd := p.sc, p.scc, p.va, p.br, p.bd
	dl, gn, hk, sp, rn, ex, mh := p.dl, p.gn, p.hk, p.sp, p.rn, p.ex, p.mh
	ga, gw, ah, eh, pe := p.ga, p.gw, p.ah, p.eh, p.pe
	dr, su, au, bk, un, up := p.dr, p.su, p.au, p.bk, p.un, p.up
	sh, mg, dg, lh, mo := p.sh, p.mg, p.dg, p.lh, p.mo
	tj, rf, ps, gr, rd, fr, st, nw, di, lg := p.tj, p.rf, p.ps, p.gr, p.rd, p.fr, p.st, p.nw, p.di, p.lg

	msgraphdoctor.Register(dr, gr)
	msgraphstatus.Register(su, gr)
	msgraphsecurity.Register(au, gr)
	msgraphmonitoring.Register(mo, cfg, gr)
	msgraphbackup.Register(bk)
	msgraphuninstall.Register(un, cfg, gr)

	pauseslash.Register(sl, ps, cfg, &s.Registry)
	pauseserver.Register(srv, cfg, ps)
	pausestatus.Register(su, ps)
	pausedoctor.Register(dr, ps)
	pausemonitoring.Register(mo, ps)
	pausebackup.Register(bk)
	pausesecurity.Register(au, ga)

	setupserver.Register(srv, cfg, fr)
	setupdoctor.Register(dr, fr)
	setupstatus.Register(su, fr)
	setupbackup.Register(bk)

	languagessetup.Register(fr, lh)
	auxiliarysetup.Register(fr, ax)
	speechsetup.Register(fr, sp)
	terminalsetup.Register(fr, tm)
	toolssetup.Register(fr, tl)
	gatewaysetup.Register(fr, gw)
	migratesetup.Register(fr, mg)
	memorysetup.Register(fr)
	contextssetup.Register(fr)
	checkpointssetup.Register(fr)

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
	doctorslash.Register(sl, dv)

	configdoctor.Register(dr)
	profiledoctor.Register(dr, pr)
	statedoctor.Register(dr, st)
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
	speechdoctor.Register(dr, sp)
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
	statesecurity.Register(au, st)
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

	statusserver.Register(srv, cfg, su)
	statusslash.Register(sl, su)

	profilestatus.Register(su, pr)
	serverstatus.Register(su, srv, cfg)
	statestatus.Register(su, st)
	configstatus.Register(su)
	runnerstatus.Register(su, rn)
	sessionsstatus.Register(su, s)
	gatewaystatus.Register(su, gw)
	terminalstatus.Register(su, tm)
	networkstatus.Register(su, nw)
	toolsstatus.Register(su, tl)
	webstatus.Register(su, w)
	packagesstatus.Register(su, pk)
	skillsstatus.Register(su, sk)
	memorystatus.Register(su, mh)
	auxiliarystatus.Register(su, ax)
	delegationstatus.Register(su, dl)
	generationstatus.Register(su, gn)
	approvalsstatus.Register(su, ap)
	secretsstatus.Register(su, sc)
	browserstatus.Register(su, br)
	botdesktopstatus.Register(su, bd)
	vaultstatus.Register(su, va)
	speechstatus.Register(su, sp)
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

	debugserver.Register(srv, cfg, dg)
	debugslash.Register(sl, dg)
	debugstatus.Register(su, dg)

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
	speechuninstall.Register(un)
	gatewayuninstall.Register(un)
	documentuninstall.Register(un)
	appuninstall.Register(un)
	backupuninstall.Register(un, bk)

	updateslash.Register(sl, updateserver.Register(srv, cfg, up))
	updatedoctor.Register(dr, up)
	updatestatus.Register(su, up)
	updatesecurity.Register(au)
	updatebackup.Register(bk)
	updateuninstall.Register(un)

	installstatus.Register(su)
	installdoctor.Register(dr)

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
	// The transports tell a landing of another agent's conversations which checkpoints of a provider's own compaction to shed
	sessionsmigrate.Register(mg, s, &t.Registry)
	speechmigrate.Register(mg, &sp.Registry)

	memoryserver.Register(srv, cfg, mh)
	memoryslash.Register(sl, mh)
	runnerserver.Register(srv, cfg, rn)
	runnerslash.Register(sl, cfg, rn, srv, ga, &s.Registry)
	serverserver.Register(srv)
	accessserver.Register(srv, cfg, ga)
	accessslash.Register(sl, cfg, ga, &s.Registry)
	gatewayserver.Register(srv, cfg, gw)
	gatewayslash.Register(sl, gw)
	apiserver.Register(srv, ah)
	acpserver.Register(srv, eh)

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
	appbackup.Register(bk)
	hooksbackup.Register(bk)
	generationbackup.Register(bk)
	statebackup.Register(bk)
	sessionsbackup.Register(bk, s)
	speechbackup.Register(bk)
	backupdoctor.Register(dr, bk)
	backupstatus.Register(su, bk)
	backupsecurity.Register(au, bk)

	statecli.Register(c, st)
	profileserver.Register(srv, pr)
	profileslash.Register(sl)
	profilecli.Register(c)
	appserver.Register(srv, cfg)
	// config check says what the saved place tools come to and which chat apps are set up but turned off
	configserver.Register(srv, cfg, &pt.Registry, credentials.Lifecycle{Providers: &pt.Registry, Credentials: &cr.Registry}, gw, tl)
	configcli.Register(c)

	providers := providerserver.Register(srv, cfg, pt, t, cr, m)
	ah.Listing(providers)
	providerstatus.Register(su, providers, pt, cr, m)
	providerdoctor.Register(dr, providers, pt, cr, m)
	modelsdoctor.Register(dr, m)
	modelsstatus.Register(su, m)
	modelsmonitoring.Register(mo, m)
	providercli.Register(c, si)

	// The transports tell an import which checkpoints of a provider's own compaction a newer live reply makes dead weight
	sessionsserver.Register(srv, cfg, s, pm, &tl.Registry, &t.Registry)
	sessionscli.Register(c, p.ssc)
	sessionsslash.Register(sl, cfg, s)
	slashserver.Register(srv, cfg, sl)
	toolsserver.Register(srv, cfg, tl)
	toolsslash.Register(sl, tl)
	toolscli.Register(c)
	promptserver.Register(srv, cfg, pm)
	promptcli.Register(c)
	promptstatus.Register(su, pm)
	promptmonitoring.Register(mo, pm)
	terminalserver.Register(srv, cfg, tm)
	terminalcli.Register(c)
	approvalsserver.Register(srv, ap, cfg, s, tm, &tl.Registry)
	approvalscli.Register(c)
	packagesserver.Register(srv, cfg, pk)
	packagescli.Register(c)
	secretsserver.Register(srv, cfg, sc)
	secretscli.Register(c, scc)
	vaultserver.Register(srv, cfg, va)
	vaultcli.Register(c)
	botdesktopserver.Register(srv, cfg, bd)
	speechserver.Register(srv, cfg, sp, pr, ap)
	speechcli.Register(c)
	extensionsslash.Register(sl, extensionsserver.Register(srv, cfg, ex, dr, dv))
	extensionscli.Register(c)
}
