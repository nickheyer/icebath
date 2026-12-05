package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/acp"
	acpserver "github.com/nickheyer/icebath/v2/internal/acp/server"
	acpstatus "github.com/nickheyer/icebath/v2/internal/acp/status"
	"github.com/nickheyer/icebath/v2/internal/api"
	apibackup "github.com/nickheyer/icebath/v2/internal/api/backup"
	apisecurity "github.com/nickheyer/icebath/v2/internal/api/security"
	apiserver "github.com/nickheyer/icebath/v2/internal/api/server"
	apistatus "github.com/nickheyer/icebath/v2/internal/api/status"
	"github.com/nickheyer/icebath/v2/internal/app"
	appapp "github.com/nickheyer/icebath/v2/internal/app/app"
	appbackup "github.com/nickheyer/icebath/v2/internal/app/backup"
	appdoctor "github.com/nickheyer/icebath/v2/internal/app/doctor"
	appserver "github.com/nickheyer/icebath/v2/internal/app/server"
	appstatus "github.com/nickheyer/icebath/v2/internal/app/status"
	appuninstall "github.com/nickheyer/icebath/v2/internal/app/uninstall"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsapp "github.com/nickheyer/icebath/v2/internal/approvals/app"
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
	backupapp "github.com/nickheyer/icebath/v2/internal/backup/app"
	backupdoctor "github.com/nickheyer/icebath/v2/internal/backup/doctor"
	backupmonitoring "github.com/nickheyer/icebath/v2/internal/backup/monitoring"
	backuprunner "github.com/nickheyer/icebath/v2/internal/backup/runner"
	backupsecurity "github.com/nickheyer/icebath/v2/internal/backup/security"
	backupserver "github.com/nickheyer/icebath/v2/internal/backup/server"
	backupslash "github.com/nickheyer/icebath/v2/internal/backup/slash"
	backupstatus "github.com/nickheyer/icebath/v2/internal/backup/status"
	backupuninstall "github.com/nickheyer/icebath/v2/internal/backup/uninstall"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	botdesktopapp "github.com/nickheyer/icebath/v2/internal/botdesktop/app"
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
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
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
	"github.com/nickheyer/icebath/v2/internal/debug"
	debugapp "github.com/nickheyer/icebath/v2/internal/debug/app"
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
	doctorapp "github.com/nickheyer/icebath/v2/internal/doctor/app"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	doctorslash "github.com/nickheyer/icebath/v2/internal/doctor/slash"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsapp "github.com/nickheyer/icebath/v2/internal/extensions/app"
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
	accessapp "github.com/nickheyer/icebath/v2/internal/gateway/access/app"
	accessbackup "github.com/nickheyer/icebath/v2/internal/gateway/access/backup"
	accessmigrate "github.com/nickheyer/icebath/v2/internal/gateway/access/migrate"
	accesssecurity "github.com/nickheyer/icebath/v2/internal/gateway/access/security"
	accessserver "github.com/nickheyer/icebath/v2/internal/gateway/access/server"
	accessslash "github.com/nickheyer/icebath/v2/internal/gateway/access/slash"
	accessstatus "github.com/nickheyer/icebath/v2/internal/gateway/access/status"
	gatewayapp "github.com/nickheyer/icebath/v2/internal/gateway/app"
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
	"github.com/nickheyer/icebath/v2/internal/install"
	installdoctor "github.com/nickheyer/icebath/v2/internal/install/doctor"
	installstatus "github.com/nickheyer/icebath/v2/internal/install/status"
	installuninstall "github.com/nickheyer/icebath/v2/internal/install/uninstall"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesapp "github.com/nickheyer/icebath/v2/internal/languages/app"
	languagesbackup "github.com/nickheyer/icebath/v2/internal/languages/backup"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	languagesdoctor "github.com/nickheyer/icebath/v2/internal/languages/doctor"
	languagesprompt "github.com/nickheyer/icebath/v2/internal/languages/prompt"
	languagessecurity "github.com/nickheyer/icebath/v2/internal/languages/security"
	languagesserver "github.com/nickheyer/icebath/v2/internal/languages/server"
	languagessetup "github.com/nickheyer/icebath/v2/internal/languages/setup"
	languagesslash "github.com/nickheyer/icebath/v2/internal/languages/slash"
	languagesstatus "github.com/nickheyer/icebath/v2/internal/languages/status"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	logsapp "github.com/nickheyer/icebath/v2/internal/logs/app"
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
	memoryapp "github.com/nickheyer/icebath/v2/internal/memory/app"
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
	migrateapp "github.com/nickheyer/icebath/v2/internal/migrate/app"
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
	modelssecurity "github.com/nickheyer/icebath/v2/internal/models/security"
	modelsstatus "github.com/nickheyer/icebath/v2/internal/models/status"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringapp "github.com/nickheyer/icebath/v2/internal/monitoring/app"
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
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	packagesbackup "github.com/nickheyer/icebath/v2/internal/packages/backup"
	packagescli "github.com/nickheyer/icebath/v2/internal/packages/cli"
	packagesdoctor "github.com/nickheyer/icebath/v2/internal/packages/doctor"
	packagesrunner "github.com/nickheyer/icebath/v2/internal/packages/runner"
	packagessecurity "github.com/nickheyer/icebath/v2/internal/packages/security"
	packagesserver "github.com/nickheyer/icebath/v2/internal/packages/server"
	packagesstatus "github.com/nickheyer/icebath/v2/internal/packages/status"
	packagesuninstall "github.com/nickheyer/icebath/v2/internal/packages/uninstall"
	"github.com/nickheyer/icebath/v2/internal/pause"
	pauseapp "github.com/nickheyer/icebath/v2/internal/pause/app"
	pausebackup "github.com/nickheyer/icebath/v2/internal/pause/backup"
	pausedoctor "github.com/nickheyer/icebath/v2/internal/pause/doctor"
	pausemonitoring "github.com/nickheyer/icebath/v2/internal/pause/monitoring"
	pauserunner "github.com/nickheyer/icebath/v2/internal/pause/runner"
	pausesecurity "github.com/nickheyer/icebath/v2/internal/pause/security"
	pauseserver "github.com/nickheyer/icebath/v2/internal/pause/server"
	pauseslash "github.com/nickheyer/icebath/v2/internal/pause/slash"
	pausestatus "github.com/nickheyer/icebath/v2/internal/pause/status"
	"github.com/nickheyer/icebath/v2/internal/peers"
	peersapp "github.com/nickheyer/icebath/v2/internal/peers/app"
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
	profileapp "github.com/nickheyer/icebath/v2/internal/profile/app"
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
	promptapp "github.com/nickheyer/icebath/v2/internal/prompt/app"
	promptcli "github.com/nickheyer/icebath/v2/internal/prompt/cli"
	promptmonitoring "github.com/nickheyer/icebath/v2/internal/prompt/monitoring"
	promptserver "github.com/nickheyer/icebath/v2/internal/prompt/server"
	promptstatus "github.com/nickheyer/icebath/v2/internal/prompt/status"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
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
	runnerapp "github.com/nickheyer/icebath/v2/internal/runner/app"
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
	secretsapp "github.com/nickheyer/icebath/v2/internal/secrets/app"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	secretsdoctor "github.com/nickheyer/icebath/v2/internal/secrets/doctor"
	secretsserver "github.com/nickheyer/icebath/v2/internal/secrets/server"
	secretsstatus "github.com/nickheyer/icebath/v2/internal/secrets/status"
	"github.com/nickheyer/icebath/v2/internal/security"
	securityapi "github.com/nickheyer/icebath/v2/internal/security/api"
	securityapp "github.com/nickheyer/icebath/v2/internal/security/app"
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
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	sessionsbackup "github.com/nickheyer/icebath/v2/internal/sessions/backup"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	sessionsdoctor "github.com/nickheyer/icebath/v2/internal/sessions/doctor"
	sessionsmigrate "github.com/nickheyer/icebath/v2/internal/sessions/migrate"
	sessionsmonitoring "github.com/nickheyer/icebath/v2/internal/sessions/monitoring"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	sessionsslash "github.com/nickheyer/icebath/v2/internal/sessions/slash"
	sessionsstatus "github.com/nickheyer/icebath/v2/internal/sessions/status"
	"github.com/nickheyer/icebath/v2/internal/setup"
	setupapp "github.com/nickheyer/icebath/v2/internal/setup/app"
	setupbackup "github.com/nickheyer/icebath/v2/internal/setup/backup"
	setupdoctor "github.com/nickheyer/icebath/v2/internal/setup/doctor"
	setupserver "github.com/nickheyer/icebath/v2/internal/setup/server"
	setupstatus "github.com/nickheyer/icebath/v2/internal/setup/status"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	shellpathapp "github.com/nickheyer/icebath/v2/internal/shellpath/app"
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
	stateapp "github.com/nickheyer/icebath/v2/internal/state/app"
	statebackup "github.com/nickheyer/icebath/v2/internal/state/backup"
	statecli "github.com/nickheyer/icebath/v2/internal/state/cli"
	statedoctor "github.com/nickheyer/icebath/v2/internal/state/doctor"
	statesecurity "github.com/nickheyer/icebath/v2/internal/state/security"
	statestatus "github.com/nickheyer/icebath/v2/internal/state/status"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusapp "github.com/nickheyer/icebath/v2/internal/status/app"
	statusserver "github.com/nickheyer/icebath/v2/internal/status/server"
	statusslash "github.com/nickheyer/icebath/v2/internal/status/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalapp "github.com/nickheyer/icebath/v2/internal/terminal/app"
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
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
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
	trajectoriesapp "github.com/nickheyer/icebath/v2/internal/trajectories/app"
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
	uninstallapp "github.com/nickheyer/icebath/v2/internal/uninstall/app"
	uninstallbackup "github.com/nickheyer/icebath/v2/internal/uninstall/backup"
	uninstalldoctor "github.com/nickheyer/icebath/v2/internal/uninstall/doctor"
	uninstallserver "github.com/nickheyer/icebath/v2/internal/uninstall/server"
	uninstallslash "github.com/nickheyer/icebath/v2/internal/uninstall/slash"
	uninstallstatus "github.com/nickheyer/icebath/v2/internal/uninstall/status"
	"github.com/nickheyer/icebath/v2/internal/update"
	updateapp "github.com/nickheyer/icebath/v2/internal/update/app"
	updatebackup "github.com/nickheyer/icebath/v2/internal/update/backup"
	updatedoctor "github.com/nickheyer/icebath/v2/internal/update/doctor"
	updatemonitoring "github.com/nickheyer/icebath/v2/internal/update/monitoring"
	updatesecurity "github.com/nickheyer/icebath/v2/internal/update/security"
	updateserver "github.com/nickheyer/icebath/v2/internal/update/server"
	updateslash "github.com/nickheyer/icebath/v2/internal/update/slash"
	updatestatus "github.com/nickheyer/icebath/v2/internal/update/status"
	updateuninstall "github.com/nickheyer/icebath/v2/internal/update/uninstall"
	"github.com/nickheyer/icebath/v2/internal/vault"
	vaultapp "github.com/nickheyer/icebath/v2/internal/vault/app"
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
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	uilang "github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

func main() {
	// Runs off the first thread of the process, which takes up the processes orphaned below it
	proc.Main(func() {
		signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			signals = append(signals, syscall.SIGHUP)
		}
		ctx, stop := signal.NotifyContext(context.Background(), signals...)
		context.AfterFunc(ctx, func() {
			stop()
			secondSignal(signals)
		})
		if err := run(ctx, os.Args[1:]); err != nil {
			// A command that printed its own failure ends with the status it names and no line of its own
			code := 1
			if status, ok := errors.AsType[interface {
				error
				ExitCode() int
			}](err); ok {
				code = status.ExitCode()
			}
			for _, line := range worded(err) {
				fmt.Fprintln(os.Stderr, line)
			}
			os.Exit(code)
		}
	})
}

// Has a second stop signal end the process as the signal does by default, once the records the log holds for the secrets of their profile
// are written
func secondSignal(signals []os.Signal) {
	second := make(chan os.Signal, 1)
	signal.Notify(second, signals...)
	go func() {
		got := <-second
		logs.Spill()
		signal.Reset(signals...)
		if self, err := os.FindProcess(os.Getpid()); err == nil && self.Signal(got) == nil {
			time.Sleep(time.Second)
		}
		os.Exit(1)
	}()
}

// The lines a failure of the run is said in, one for each error it holds: a server's refusal without the name of its code, as the app
// shows it, every other in its own words, and none for an error that says nothing
func worded(err error) []string {
	if failure, ok := err.(*connect.Error); ok && failure.Message() != "" {
		return []string{failure.Message()}
	}
	if several, ok := err.(interface{ Unwrap() []error }); ok {
		var lines []string
		for _, each := range several.Unwrap() {
			lines = append(lines, worded(each)...)
		}
		return lines
	}
	if text := err.Error(); text != "" {
		return []string{text}
	}
	return nil
}

// How this process was asked to run, settled before anything of icebath is made: the words of the command line with the profile taken
// out of them, the folder of settings and profiles, whether it serves, what a start in the container image of icebath found, and the
// profile picked with what picked it
type asked struct {
	args    []string
	dir     string
	serving bool
	boot    profile.Boot
	picked  string
	by      string
	yolo    bool
}

// icebath as one process makes it: every host made and every feature registered into them, and nothing started
type program struct {
	// Starts it as the process was asked to run and runs it until it ends, letting go of all the hosts hold through stop as it returns
	start func(asked) error
	// Lets go of what the hosts hold, as the start returns and for one made and never started
	stop func() error
	// The terminal app with the screens of every feature, and the server with their services, which a run's window or server runs on
	app    *app.App
	server *server.Server
}

func run(ctx context.Context, args []string) error {
	// -p/--profile, ICEBATH_HOME or the variables of the program that started this one pick the profile of this run, otherwise it opens
	// with the one icebath opens with. The run has it to itself, and every process it starts carries it in the environment that process is
	// given
	flag, args, err := profilecli.Pick(args, os.Stderr)
	if err != nil {
		return err
	}
	// icebath server serves here, ahead of the command line. Asked for help, it leaves that to the command line like every other command
	serving := len(args) > 0 && args[0] == "server" && !cli.Helped(args[1:])
	// In the container image of icebath, a process started as root works as the account of the image: the first process of the container
	// and a server give it the ids ICEBATH_UID and ICEBATH_GID ask for first, and refuse to start as another user of the image
	boot, err := profile.Booted(serving || os.Getpid() == 1)
	if err != nil {
		return err
	}
	// The folder of settings and profiles: ICEBATH_HOME, otherwise the user's config folder's. A profile's folder named there picks that
	// profile
	dir, pinned, err := profile.Home()
	if err != nil {
		return err
	}
	picked, by := profile.Chosen(flag, pinned)
	// Under sudo the profile may be one only the user who ran sudo has, whose folder the run then works in
	name := picked
	if name == "" {
		name = profile.Opening(dir)
	}
	if name != "" {
		if sudo := profile.SudoHome(dir, name); sudo != "" {
			dir, picked = sudo, name
		}
	}
	// -z PROMPT answers one prompt and prints the reply, as chat -z does
	if len(args) > 0 && (args[0] == "-z" || args[0] == "--oneshot" || strings.HasPrefix(args[0], "--oneshot=") || strings.HasPrefix(args[0], "-z=")) {
		args = append([]string{"chat"}, args...)
	}
	// Sessions this terminal starts run without asking. The window's requests carry it, and no child process inherits it
	yolo := config.Yes(os.Getenv("ICEBATH_YOLO_MODE"))
	if i, end := slices.Index(args, "--yolo"), slices.Index(args, "--"); i >= 0 && (end < 0 || i < end) {
		args = slices.Delete(slices.Clone(args), i, i+1)
		yolo = true
	}

	// What ends this process as a stop signal would end it, once an uninstall took the program or the data of every profile, or the memory
	// watch reached its last level
	ctx, end := context.WithCancel(ctx)
	defer end()
	return compose(ctx, end, config.New(dir)).start(asked{args: args, dir: dir, serving: serving, boot: boot, picked: picked, by: by,
		yolo: yolo})
}

// Makes icebath as one process runs it, over the settings of its folder: every host, each wired to those it counts on, and every feature
// registered into them, in the order the process starts with, and nothing started, no store opened and no profile loaded. What a registry
// refuses of a registration, such as a section whose key leaves the tree or a check registered twice, it refuses here. The end is what a
// feature that ends the process calls
func compose(ctx context.Context, end context.CancelFunc, cfg *config.Config) *program {
	// Every connection the process opens tries IPv4 first while Prefer IPv4 says so: read before anything dials, and again as it changes
	nw := network.New(cfg)
	// The malware check MCP servers and the skills hub share
	osvconfig.Register(cfg)
	// Which background work waits while the computer runs on its battery, which each feature asks of internal/power as it starts the work
	powerconfig.Register(cfg)
	// How long the media caches the chat apps and the API keep the files people send in hold each file
	mediacacheconfig.Register(cfg)
	// The log files every process writes its records to once the settings are read, each record to the logs of the profile it belongs to,
	// its warnings and errors apart, every text masked
	lg := logs.New(cfg)
	// What shows why icebath is slow or large: the CPU profile each process writes while the settings name a file, the memory dumps, and the
	// memory watch that lets caches go and dumps as the memory nears what the process may use, ending it cleanly at the last
	di := diagnostics.New(cfg)
	pr := profile.New(cfg)
	// The log files of a profile are let go before its folder moves or goes, its records kept in the logs of no profile meanwhile
	pr.Register(lg)
	st := state.New(cfg)
	pr.Register(st)
	srv := server.New(cfg)
	// This process's record in the settings folder, set as the process starts
	var self *running.Self
	// Whether the session store's upkeep has started in this process
	var storing atomic.Bool
	a := app.New(cfg)
	c := cli.New()
	p := provider.New(cfg)
	// The .env writer refuses the variables that name the program a provider starts
	cfg.Launching(p.Registry.LaunchEnv)
	cn := providerapp.New()
	si := providercli.New()
	// Sign-ins typed in this terminal read the environment of their profile here, or this computer's own on another computer's server
	si.Env(a.Getenv)
	t := transport.New(cfg)
	t.Describe(&p.Registry)
	cr := credentials.New()
	cr.Keep(cfg)
	m := models.New(cfg, &p.Registry)
	// The agent's lifecycle hook points, which plugins and the user's shell hooks set callbacks on
	hk := hooks.New(cfg)
	// The moments the core features fire hook points at, which the hooks screen and Doctor say of each point. Plugins say their own
	hk.Register(hooks.Sites(slices.Concat(tools.Fires, sessions.Fires, auxiliary.Fires, approvals.Fires, terminal.Fires, skills.Fires,
		projectshooks.Fires, speech.Fires, credentials.Fires, gateway.Fires)))
	// An account benched as it reached a limit or its sign-in was refused is told to the hooks of its profile
	cr.Hooking(hk)
	tl := tools.New(cfg, hk)
	s := sessions.New(cfg, hk)
	sl := slash.New()
	pm := prompt.New()
	tv := toolsapp.New()
	w := web.New(cfg)
	ax := auxiliary.New(cfg, &p.Registry, m, hk)
	ax.Register(sessions.Titles{})
	ax.Register(profileserver.Describer{})
	// What the helper calls of a profile took moves with the profile as it is renamed and goes as it is deleted
	pr.Register(ax)
	ap := approvals.New(cfg, ax, hk)
	tm := terminal.New(cfg, hk)
	// Commands see the variables any provider reads its key or endpoint from only when the profile passes them through
	tm.Managing(p.Registry.CredentialEnv)
	// The programs the commands start that honour a variable for it try IPv4 first while the process does
	networkterminal.Register(tm)
	// A program run for a profile, such as git copying a distribution, gets the environment the terminal gives the profile's commands
	pr.Spawning(tm.ChildEnv)
	pk := packages.New(cfg)
	// A program the package manager runs for a profile, such as uv or npm installing what a feature needs, gets the environment the
	// terminal gives the profile's commands
	pk.Spawning(tm.ChildEnv)
	// A library a program of the package manager needs from the distribution, such as Node's libatomic, is installed through sudo as it
	// runs here, its password asked at the windows
	pk.Sudoing(tm.Sudo)
	// What features add to the pages of their programs on Programs
	pg := packagesapp.New()
	sk := skills.New(cfg, &tl.Registry, pk, hk)
	mc := mcp.New()
	cx := contexts.New(cfg, &tl.Registry)
	ln := launch.New(cfg)
	wt := worktrees.New(cfg, s, tm)
	// The record of trees follows a renamed profile's folder
	pr.Register(worktrees.Profiles{Worktrees: wt})
	// Named groups of folders of this computer sessions work in, kept once for every profile, and the one each profile works in
	pj := projects.New(cfg, s, tm)
	// A session made with no folder named, such as one of a chat app or a scheduled job, starts in the main folder of the project its
	// profile works in
	s.Placing(pj.Folder)
	// A session moves only into a folder the tools of its profile may read, and the hook point on_session_move hears of every move
	pj.Guarding(tl.Registry.Unreadable)
	projectshooks.Register(pj, hk)
	// The environment every profile reads its variables through: its .env and what its secret stores supply over this process's
	sc := secrets.New(cfg)
	scc := secretscli.New()
	ss := secretsapp.New()
	va := vault.New(cfg)
	pr.Register(sc)
	pr.Register(va)
	pr.Register(tm)
	pr.Register(s)
	s.OnRelease(tm.Release)
	s.OnRelease(sk.Release)
	s.OnRelease(va.Release)
	// What the approvals keep of a session, such as what was allowed for the rest of it, goes as the session is closed or deleted
	s.OnRelease(ap.Release)
	// The Chromium of this machine and the cloud browsers, and each profile's own screen that computer use and the browser drive
	br := browser.New(cfg, pk)
	bd := botdesktop.New(cfg, tm, br)
	pr.Register(botdesktop.Profiles{Desktop: bd})
	pr.Register(credentials.Profiles{Credentials: cr, Providers: &p.Registry, Config: cfg})
	// Backends that decide where each subagent of delegate_task runs
	dl := delegation.New(cfg)
	// Services that make images and videos for image_generate and video_generate
	gn := generation.New(cfg)
	// Voices, recognizers and wake engines that text_to_speech, transcription and voice mode run on
	sp := speech.New(cfg, pk, tm, &p.Registry, &cr.Registry, &t.Registry, ax, hk, &tl.Registry)
	// A new profile takes the speech and voice settings of the profile it was made from
	pr.Register(speech.Profiles{Config: cfg})
	// The one way features start sessions nobody types into, such as scheduled jobs, webhooks, loops and background tasks: their runs, kept
	// in each profile's folder, the limit of each profile across every process, their deliveries, and the claim on each profile's schedules,
	// held by a terminal on the profile or else by the server
	rn := runner.New(cfg, &tl.Registry, &s.Registry, tm)
	// The services watch wakes when its folders or the sleepers' files change. Databases get a name watch, which opens none of them, so
	// SQLite keeps its locks on a board's database
	rn.Notices(fsx.NewWatch(), fsx.NewNameWatch())
	pr.Register(rn)
	// A terminal claims the schedules and chat apps of the profiles its windows are on and its sessions run on, and no others
	rn.Using(pr.Using)
	pr.Working(func() []string {
		// Sessions run here only once the store's upkeep started. Before that the store stays closed
		if !storing.Load() {
			return nil
		}
		var names []string
		for _, session := range ownedSessions(s, "") {
			if session.GetOwner().GetProcess() == self.Key() && !slices.Contains(names, session.GetProfile()) {
				names = append(names, session.GetProfile())
			}
		}
		return names
	})
	// The profiles of the sessions here are found again each time this process takes a session to run or lets one go
	s.OnOwning(pr.Worked)
	// A profile can't be renamed or deleted while another process runs a session or a job of it
	pr.Elsewhere(func(name string) string {
		if why := rn.Elsewhere(name); why != "" {
			return why
		}
		for _, session := range ownedSessions(s, name) {
			switch owner := session.GetOwner(); {
			case owner.GetProcess() == self.Key():
			case owner.GetPurpose() == running.AsServer:
				return "The server is running a session for the profile " + name + ". Close it there, or wait for it to finish."
			default:
				return "Another terminal is running a session for the profile " + name + ". Close it there, or wait for it to finish."
			}
		}
		return ""
	})
	// Each window reads the notices of its profile once, through its own connection
	s.Noticing(srv.Notices)
	// Every place runs come from, such as each chat app, scheduled jobs and the API, is one a user may set the tools of
	tl.Placing(rn.Places)
	// Insights name each place sessions come from as the Tools screen does, and count the skills of each profile the skill tools loaded and
	// changed, with those of its skills nothing used
	s.Naming(rn.Places)
	s.Skilling(sk.Insights)
	// A change to skills held for approval, as nobody could give it where it was made, is told once in the sessions of its profile
	sk.Telling(srv.Notices.Tell)
	// Who may write to the chat apps of each profile: the people its settings list, those it approved, and the pairing codes strangers get.
	// The people let in go with the profile and follow a copy that takes its chat apps
	ga := access.New(cfg)
	pr.Register(ga)
	// The chat apps people write to the agent on, such as Telegram and Slack: the connection each profile keeps to every app it set up,
	// held by the icebath that runs the profile's schedules, the session each chat talks to, and how replies and results go back there.
	// The files people send are kept in the profile's media caches, which its sandboxes are handed
	gw := gateway.New(cfg, rn, &s.Registry, &tl.Registry, ga, tm, hk, &sl.Registry)
	rn.Register(gw)
	// A new profile leaves the chat apps of the one it is made from behind unless it is a copy made to take them, refused while they connect
	pr.Register(gateway.Profiles{Gateway: gw})
	// A file of this computer a feature sends on to a person, such as one a member of a room shares, is refused as a chat refuses it
	rn.Screening(gw.Unsendable)
	// Who may write is decided over the chat apps of each profile as their host lists them
	ga.Listing(gw.Access)
	// A stranger who writes to a chat app is told of in the sessions of the profile, and someone just approved hears so in the chat their
	// pairing code was given in, through the connection this icebath holds there
	ga.Telling(srv.Notices.Tell)
	ga.Answering(gw.Tell)
	// The HTTP API other programs reach the agent through, such as the requests of an OpenAI client: icebath server serves its routes
	// beside the services, each profile under a key of its own, and every request the agent answers is a run, as a scheduled job is. It
	// lists the tools and the skills of a profile, and hands the chat apps what they are posted at its address
	ah := api.New(cfg, rn, &s.Registry, &p.Registry, tm, tl, &sk.Registry, gw)
	rn.Register(ah)
	// The agent as code editors reach it over the Agent Client Protocol: icebath server serves it beside the API, under the key of
	// each profile, and an editor is a window on the sessions it follows, which the profile keeps like any other
	eh := acp.New(cfg, &s.Registry, &tl.Registry, &sl.Registry, tm)
	// The extensions each profile installs: their catalog, the code they run and what it registers into the registries below
	ex := extensions.New(cfg, &tl.Registry, &sk.Registry, tm, pk, &s.Registry)
	pr.Register(ex)
	// A validation of an extension says which of its slash commands another command of the profile has taken already
	ex.Commanding(sl.Commands)
	// The questions extensions ask the profile's helper models run on helper tasks of their own, which answer their requests for one, their
	// tokens priced by what is known of models and counted to the session a question names
	auxiliaryextensions.Register(ex, ax, &p.Registry, &t.Registry, &cr.Registry, m, &s.Registry)
	// What extensions do in the chats of the profile's apps, and the messages they put into chats' sessions, go through the chat apps' own
	// connections, in the chats the user allows each extension
	gatewayextensions.Register(ex, gw)
	// What the agent remembers across sessions: the notes of each profile, the writes waiting for the user and the outside services that
	// remember for it
	mh := memory.New(cfg, s, sk)
	pr.Register(mh)
	// A compaction of a session hands the memory service of its profile what it is about to fold away first, and the summary what it keeps
	cx.Remembering(mh.PreCompress, mh.Checkpoints)
	// The helper model that turns a message into the question memory is searched with, a task among the helper models
	memoryauxiliary.Register(ax)
	// The memory the sessions let go of goes back to the system once nothing has run for a while, as the profiles say what runs, by a
	// service of the runner while icebath runs
	cx.Quieting(pr.Busy)
	contextsrunner.Register(rn, cx)
	// The other icebaths each profile reaches over their HTTP API, by the name it gives each and with the key its profile there takes, which
	// the rooms seat members of and share rooms with
	pe := peers.New(cfg)
	// What every feature checks of this install and repairs, which /doctor and the Doctor page run
	dr := doctor.New(cfg)
	// What every feature says of itself in the report of this install, which /system and the System page show
	su := status.New(cfg)
	// What makes this install unsafe as each feature is set up and the known flaws of what it runs, which /security and the Security page
	// show, audited as a long-lived server starts and every while after
	au := security.New(cfg)
	// Backups of the installation: the archives, the snapshots, those taken on a schedule in the icebath that runs the schedules and
	// before an update, and their restore, each profile held from renames and deletes while its files are written over
	bk := backup.New(cfg, pr, rn)
	// The schedule of backups and the restores other icebaths made are taken care of by a service of the runner while icebath runs
	backuprunner.Register(rn, bk)
	// The commands of the programs the package manager installed are linked onto PATH, and in the image what it ships is pinned, by a service
	// of the runner while icebath runs
	packagesrunner.Register(rn, pk)
	// The removal of icebath from this computer, or of the data of its profiles, every feature saying what it left outside the folders of
	// the profiles. Once it took the program or every profile's data for a window of another process, this process ends as a stop signal
	// would end it
	un := uninstall.New(cfg, pr)
	// Updates of icebath itself: the look for a newer version of the channel its install follows, the update and its records, the backup
	// taken before it and the databases checked after it, and what the new program owes at its first start
	up := update.New(cfg, pk, bk)
	// A server the system's own service manager runs is started again through sudo as it runs here, its password asked at the windows
	up.Sudoing(tm.Sudo)
	// The shells of the user: the command icebath and the shell commands of the profiles on their PATH with the completions of icebath,
	// and what an install script leaves the first start to finish, the completions and the programs the features use, told in the sessions
	sh := shellpath.New(cfg, pk)
	sh.Telling(srv.Notices.Tell)
	// Bringing in the setups of other agent programs, such as Claude Code and OpenClaw: what of each can come into a profile, the import
	// through the features that take each thing, a snapshot first, and the offer at a profile's first start, told in the sessions
	mg := migrate.New(cfg, pr, bk)
	mg.Telling(srv.Notices.Tell)
	un.Ending(end)
	// The memory watch ends this process as a stop signal ends it at its last level, after it told the sessions of the profile why. At its
	// high level the cards of the window and the pictures the window laid out let go of what they drew
	di.Ending(end)
	// Memory warnings concern the whole process, so every profile gets them
	di.Telling(func(_, text string) { srv.Notices.Tell("", text) })
	di.Shedding(a.Shed)
	// The debug report a user shares to ask for help: the setup summary and the ends of the logs, shown as it will leave, uploaded to the
	// paste services the plugins bring, and the pastes deleted once their time is up by a service of the runner while icebath runs
	dg := debug.New(cfg, su)
	debugrunner.Register(rn, dg)
	// The languages icebath speaks to people in: the catalogs it carries, each profile's own and the language packs of its extensions, and
	// the one each request, window, session and run speaks
	lh := languages.New(cfg)
	// Each request of a window speaks the language the window names, otherwise what its profile speaks, and one of the HTTP API the
	// languages it accepts. Each chat of a chat app its own, otherwise the profile's, otherwise what the app says of the user
	srv.Speaking(lh.Asked)
	srv.Accepting(lh.Accepting)
	gw.Speaking(lh.For)
	// What every feature measures of itself and the events it tells of, sent to an OpenTelemetry collector once a user turns the export
	// on, and served for Prometheus at /metrics where the settings let it, by a service of the runner while icebath runs
	mo := monitoring.New(cfg)
	monitoringrunner.Register(rn, mo)
	// Every warning and error the log writes is told to monitoring as a diagnostic event, its text left in the log files
	lg.Watching(mo.Logged)
	// The tokens a text or a request takes for a model, counted with the model's own tokenizer as the provider plugins name it: the
	// tokenizers fetched once through the package manager's checked downloads into icebath's folder, the provider's own counting and the
	// estimate standing in where none is at hand
	tk := tokenizers.New(cfg, pk, &t.Registry)
	// The tokenizers kept listed with the programs, checked against the digests they were downloaded with, counted with their size in the
	// report, and never held by a backup, as they are downloaded again
	tokenizerspackages.Register(pk, tk)
	tokenizersdoctor.Register(dr, tk)
	tokenizersstatus.Register(su, tk)
	tokenizersbackup.Register(bk)
	// Sessions kept as the trajectories training tools read: saved as their replies end while the settings say so, the files every feature
	// keeps, their upload to the user's Hugging Face dataset, and their compression to a token budget with summaries of a helper model, the
	// compressions held by a service of the runner while icebath runs
	tj := trajectories.New(cfg, ax, &p.Registry, &t.Registry, &cr.Registry, tk)
	trajectoriesrunner.Register(rn, tj)
	trajectoriesauxiliary.Register(ax)
	// The @ references a user writes in a message, such as @file:main.go or @diff: the prefixes the plugins bring, the one expansion
	// every message goes through before the model reads it, and the completion of what is typed after an @
	rf := references.New(cfg)
	// The emergency stop: a stop over everything or over a profile, kept on disk and watched by a service of the runner, so one put in
	// force or lifted in any icebath of this computer holds here within seconds. While it holds, runs wait for their turn and their results
	// to go, the runs going on stop, and a chat's message is answered with the notice
	ps := pause.New(cfg)
	pauserunner.Register(rn, ps)
	runnerpause.Register(ps, rn)
	gatewaypause.Register(ps, gw)
	// A request of an extension that starts work, such as a message to a session or a subagent, is refused while a stop holds its profile
	extensionspause.Register(ps, ex)
	// Microsoft Graph for every feature: the app registration of each profile, otherwise the sign-in of a chat app of the same
	// organisation, the subscriptions the features ask for kept made and renewed by a service of the runner, and the one receiver of what
	// Microsoft posts, served among the API's routes that take no key
	gr := msgraph.New(cfg, gw)
	msgraphrunner.Register(rn, gr)
	msgraphapi.Register(ah, gr)
	// The one redaction of logs, debug reports and what leaves this computer: the patterns it carries, and those the plugins and the
	// extensions of the profiles add, put in force once they registered and again whenever what they add changes
	rd := redact.New()
	// The first run of each profile: the steps of setting icebath up every feature offers with what this computer and the profile have of
	// each, how far the user got, the tries of the steps that prove themselves and the blank slate
	fr := setup.New(cfg)
	defaults.Register(plugins.New(cfg, srv, a, c, pr, p, cn, si, t, cr, m, tl, s, sl, pm, tv, w, ax, tm, sk, mc, ap, pk, cx, ln, wt, pj, sc, scc, ss, va, br, bd, dl, gn, hk, sp, rn, ex, mh, pg, gw, ah, eh, pe, dr, su, au, bk, un, dg, lh, mo, mg, tj, tk, rf, ps, gr, rd, fr))
	rd.Refresh()
	// Microsoft Graph checked by the doctor and from outside, reported, audited for the secrets it keeps, measured, its subscriptions and
	// keys in backups as credentials, and its subscriptions deleted at Microsoft when the data of their profile goes
	msgraphdoctor.Register(dr, gr)
	msgraphstatus.Register(su, gr)
	msgraphsecurity.Register(au, gr)
	msgraphmonitoring.Register(mo, cfg, gr)
	msgraphbackup.Register(bk)
	msgraphuninstall.Register(un, cfg, gr)
	// The emergency stop as /pause and /unpause, its screen and the dial on the bar of the app, the service windows and programs ask, what
	// the health of icebath tells of it, the report of the install, the doctor's check that lifts it, what monitoring measures, what a backup
	// keeps of it, and who may pause icebath from a chat
	pauseslash.Register(sl, ps, cfg, &s.Registry)
	pauseserver.Register(srv, cfg, ps)
	pauseapp.Register(a)
	pausestatus.Register(su, ps)
	pausedoctor.Register(dr, ps)
	pausemonitoring.Register(mo, ps)
	pausebackup.Register(bk)
	pausesecurity.Register(au, ga)
	// The first run as /setup and the screen that opens by itself while it is due, the service windows ask, what icebath needs that is not
	// set up in the doctor and the report of the install, and how far it got in every backup
	setupserver.Register(srv, cfg, fr)
	setupapp.Register(a)
	setupdoctor.Register(dr, fr)
	setupstatus.Register(su, fr)
	setupbackup.Register(bk)
	// The steps the core features offer the first run: the language first, the helper models, voice, where commands run, the tools, the chat
	// apps and the setup of another agent. And what the blank slate turns off of memory, of long sessions and of the file checkpoints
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
	// References are completed in the app, their prefixes are checked by the doctor, their reads outside a session's folder are audited,
	// their status is reported, and expanded messages and references are measured
	referencesserver.Register(srv, cfg, rf, s)
	referencesdoctor.Register(dr, rf)
	referencesstatus.Register(su, rf)
	referencessecurity.Register(au, gw)
	referencesmonitoring.Register(mo, rf)
	// Trajectories as the app, /trajectory in a session and other programs reach them, their folder checked, audited and kept in backups, what
	// lies outside the profiles' folders removed with their data, and the sessions saved and the compressions measured
	trajectoriesslash.Register(sl, trajectoriesserver.Register(srv, cfg, tj))
	trajectoriesapp.Register(a)
	trajectoriesdoctor.Register(dr, tj)
	trajectoriesstatus.Register(su, tj)
	trajectoriessecurity.Register(au)
	trajectoriesbackup.Register(bk)
	trajectoriesuninstall.Register(un)
	trajectoriesmonitoring.Register(mo, tj)
	// The languages as the app, /language in a session and other programs reach them, their catalogs checked and reported, the folder others
	// could change audited, the profile's own catalogs in its backups, and the agent told the user's language
	languagesserver.Register(srv, cfg, lh)
	languagesapp.Register(a)
	languagesslash.Register(sl, cfg, lh, s)
	languagesdoctor.Register(dr, lh)
	languagesstatus.Register(su, lh)
	languagessecurity.Register(au, lh)
	languagesbackup.Register(bk)
	languagesprompt.Register(pm, lh)
	// What the redaction masks listed in the report of the install with where each pattern comes from, and the patterns it refused in the
	// doctor with why
	redactdoctor.Register(dr, rd)
	redactstatus.Register(su, rd)
	// Monitoring as the app, /monitoring and other programs reach it with /metrics beside the services, what keeps the export from going in
	// the doctor, where it sends in the report of the install, an export in clear and measures open to anyone in the audit, and its key never
	// in a backup
	monitoringslash.Register(sl, mo, srv)
	monitoringserver.Register(srv, cfg, mo)
	monitoringapp.Register(a)
	monitoringdoctor.Register(dr, mo)
	monitoringstatus.Register(su, mo)
	monitoringsecurity.Register(au, mo)
	monitoringbackup.Register(bk)
	// What the core features measure of themselves and tell of: the server and whether icebath is well, the services, runs and deliveries
	// of the runner, the connections of the chat apps, the log files, the updates, the backups, the security audit, the processes left in
	// the background, the approvals waiting, the profiles, the peers, the extensions, the sessions kept, what the agent remembers, the agent
	// desktops and the debug reports kept online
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
	// The background work waiting for the wall, the computer going onto its battery and back, and its battery falling low. With what waits
	// among the rows of this computer and in the doctor, which warns of work held a day
	powermonitoring.Register(mo, cfg)
	powerstatus.Register(su)
	powerdoctor.Register(dr)
	// The searches the agent runs for the tools of a large catalog and the calls it makes of what they find, as the tools host tells them
	toolsmonitoring.Register(mo, tl)
	// The calls of the helper models of every task, icebath's own and those extensions bring: calls, tokens and cost
	auxiliarymonitoring.Register(mo, ax)
	// The words of the doctor, which /doctor answers and the doctor of the extensions runs its checks through
	dv := doctorserver.Register(srv, cfg, dr)
	doctorslash.Register(sl, dv)
	doctorapp.Register(a)
	// What the doctor checks of the core of icebath: the config files and the keys they hold, the folder of the profile, the other profiles
	// and the start in the container image, the server the apps run on, the store of the sessions, the tools that can't run, where commands
	// run, the programs the features use, the chat apps, the runs, the helper models, the memory service, the secret stores, the vault,
	// speech, the web services, the services that draw, the extensions, the folders of the projects, the checkpoints, the agent desktop and
	// the subagents
	configdoctor.Register(dr)
	profiledoctor.Register(dr, pr)
	statedoctor.Register(dr, st)
	sessionsdoctor.Register(dr, s)
	toolsdoctor.Register(dr, tl)
	terminaldoctor.Register(dr, tm)
	// The doctor asks whether the hosts icebath uses answer over IPv6, and offers Prefer IPv4 where only IPv4 does
	networkdoctor.Register(dr, nw, &p.Registry)
	packagesdoctor.Register(dr, pk)
	gatewaydoctor.Register(dr, gw)
	runnerdoctor.Register(dr, rn)
	auxiliarydoctor.Register(dr, ax, &p.Registry)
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
	// Whether the channel approval prompts go through is there to ask the user
	approvalsdoctor.Register(dr, ap)
	// Whether the browser runs the Chromium the image of icebath pins
	browserdoctor.Register(dr, br)
	// Whether the processes that end in the container icebath runs in are reaped, and whether the system let it have the open files and
	// memory arenas its settings ask
	serverdoctor.Register(dr, srv)
	// The security audit as the app, /security, other programs and the HTTP API reach it, run on every profile as a long-lived server starts,
	// the user on each told of what is serious
	securityserver.Register(srv, cfg, au)
	securityapp.Register(a)
	securityslash.Register(sl, cfg, au, ga, &s.Registry)
	securityapi.Register(ah, au)
	au.Telling(srv.Notices.Tell)
	s.OnStart(au.Start)
	// Doctor runs every check of the audit under Safety, and the report of the install says when the audit last ran and what stands
	securitydoctor.Register(dr, au)
	securitystatus.Register(su, au)
	// What can make the core of icebath unsafe: the icebath folder and the files of keys, keys in plain settings, who reaches the server and
	// the API, the server windows use, who may write on chat apps and how they connect, asking before commands, what commands are handed,
	// what tools show the model, how providers are reached, and the programs the package manager installed with the packages they hold
	configsecurity.Register(au)
	serversecurity.Register(au)
	statesecurity.Register(au, st)
	apisecurity.Register(au)
	accesssecurity.Register(au, ga)
	gatewaysecurity.Register(au, gw)
	approvalssecurity.Register(au, ap)
	terminalsecurity.Register(au)
	toolssecurity.Register(au, tl)
	providersecurity.Register(au, &p.Registry)
	packagessecurity.Register(au, pk)
	// And of the rest of the core: the scripts automations run, the key of the vault, the browser the agent drives, and the code of the
	// extensions and the skills from the hub, scanned again with the guard of installs
	runnersecurity.Register(au)
	vaultsecurity.Register(au, va)
	browsersecurity.Register(au)
	extensionssecurity.Register(au, ex, &sk.Registry)
	skillssecurity.Register(au, &sk.Registry)
	// Peers whose keys go over plain http, and a public address that would carry the grants of seats in clear
	peerssecurity.Register(au, pe)
	statusserver.Register(srv, cfg, su)
	statusapp.Register(a)
	statusslash.Register(sl, su)
	// What the core features say of themselves in the report of the install: the profiles, the server and where windows run, the settings
	// changed, the runs and schedules, the sessions, the chat apps, where commands run, the tools, web search, the programs, the skills,
	// what the agent remembers, the helper models, subagents, images and video, approvals and the secret stores
	profilestatus.Register(su, pr)
	serverstatus.Register(su, srv, cfg)
	statestatus.Register(su, st)
	configstatus.Register(su)
	runnerstatus.Register(su, rn)
	sessionsstatus.Register(su, s)
	gatewaystatus.Register(su, gw)
	terminalstatus.Register(su, tm)
	// The report of the install says which family of addresses connections try first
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
	// And those of the rest: the browser, the agent desktop, the vault, voice, extensions, hooks, projects, long sessions, the HTTP
	// API, code editors and who may write to the chat apps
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
	// The log files of the process, which the debug report carries
	logsstatus.Register(su, lg)
	// The logs every feature names in the report of the install are listed with those of icebath and kept within their size
	lg.Naming(logsstatus.Named(su))
	// Those logs are looked at for their size only while a program icebath started may still run and write one of them
	lg.Outliving(func() bool { return terminal.Outliving(cfg) })
	// Every record of a profile has the values the profile keeps as secrets masked wherever they stand, and every notice a window takes
	// the values of its profile
	lg.Knowing(status.Logged)
	srv.Notices.Masking(lg.Hide)
	// The logs as the app, /logs and other programs read them, the words of /logs going through the verbs the service runs on
	logsslash.Register(sl, logsserver.Register(srv, cfg, lg))
	logsapp.Register(a)
	// Logs that can't be written and processes that ended without stopping, in the doctor. Logs others can read, in the audit. And the
	// stamps of the processes running, never in a backup
	logsdoctor.Register(dr, lg)
	logssecurity.Register(au, lg)
	logsbackup.Register(bk)
	// The debug report as the app, /debug and other programs reach it, and the reports shared and kept online in the report of the install
	debugserver.Register(srv, cfg, dg)
	debugapp.Register(a)
	debugslash.Register(sl, dg)
	debugstatus.Register(su, dg)
	// The memory dumps as /heapdump writes and lists them, the memory and the dumps in the report of the install and the doctor, the dumps
	// never in a backup, and the dumps and the CPU profile written outside the settings folder going with the program
	diagnosticsslash.Register(sl, di)
	diagnosticsstatus.Register(su, di)
	diagnosticsdoctor.Register(dr, di)
	diagnosticsbackup.Register(bk)
	diagnosticsuninstall.Register(un, di)
	// Removing icebath from this computer as the app, /uninstall and other terminals reach it, what the last one left behind checked and
	// reported, and its record never in a backup
	uninstallserver.Register(srv, un)
	uninstallapp.Register(a)
	uninstallslash.Register(sl, un)
	uninstalldoctor.Register(dr, un)
	uninstallstatus.Register(su, un)
	uninstallbackup.Register(bk)
	// The core features' leftovers outside the profile folders: the install with the other terminals and servers, the programs icebath
	// started that still run, the profile shell commands, the vault keys in the keychain, the agent desktop lock and packages, the package
	// manager's downloads, the voice recordings, the chat account locks, the document converter cache and the terminal key settings
	others := installuninstall.Register(un, tm)
	terminaluninstall.Register(un, tm)
	profileuninstall.Register(un)
	vaultuninstall.Register(un, va)
	botdesktopuninstall.Register(un)
	packagesuninstall.Register(un, pk)
	speechuninstall.Register(un)
	gatewayuninstall.Register(un)
	documentuninstall.Register(un)
	appuninstall.Register(un)
	// The folder of the archives of the backups when the settings put it outside the settings folder
	backupuninstall.Register(un, bk)
	// Updates of icebath as the app, /update, chat apps and other programs reach them, the app told what befalls them and what an update of
	// another process asks of its own. What an update left or owes checked and reported, what updating can make unsafe, what of it every
	// backup holds, and what it leaves outside the settings folder
	updateslash.Register(sl, updateserver.Register(srv, cfg, up))
	updateapp.Register(a, client.InProcess(srv.Services, nil))
	updatedoctor.Register(dr, up)
	updatestatus.Register(su, up)
	updatesecurity.Register(au)
	updatebackup.Register(bk)
	updateuninstall.Register(un)
	// How this icebath came onto the computer in the report of the install, and the package a package manager keeps it in checked: that it
	// still knows icebath, the version it records, and a program it put in place since that the windows and the server do not run yet
	installstatus.Register(su)
	installdoctor.Register(dr)
	// The shells of the user as the app, /path and other programs reach them: how they find icebath, the commands of the profiles and the
	// completions, and setting them up. The icebath command checked by the doctor and reported with the install, the folders put on PATH
	// in the audit, and the record of what the first start after an install settled, which is never in a backup
	shellpathslash.Register(sl, sh)
	shellpathserver.Register(srv, sh)
	shellpathapp.Register(a)
	shellpathdoctor.Register(dr, sh)
	shellpathstatus.Register(su, sh)
	shellpathsecurity.Register(au, sh)
	shellpathbackup.Register(bk)
	// Bringing in other agents' setups as the app, /migrate and other programs reach it, the words of /migrate going through the verbs the
	// service runs on. Imports cut short and sources changed since in the doctor, what was brought in in the report of the install, kept
	// files holding keys and sources others can change in the audit, the record in every backup, and the folders put aside an uninstall
	// leaves
	migrateslash.Register(sl, migrateserver.Register(srv, cfg, mg))
	migrateapp.Register(a)
	migratedoctor.Register(dr, mg)
	migratestatus.Register(su, mg)
	migratesecurity.Register(au)
	migratebackup.Register(bk)
	migrateuninstall.Register(un)
	// What the core features take in of another agent's setup, each through its own door: settings and the variables of the .env with what
	// a key changes, providers with their keys and sign-ins, memory, command rules, the people who may write on chat apps, and sessions; the
	// keys the voices read named so a voice key comes under them
	configmigrate.Register(mg, credentials.Lifecycle{Providers: &p.Registry, Credentials: &cr.Registry})
	providermigrate.Register(mg, &p.Registry, &cr.Registry)
	memorymigrate.Register(mg)
	approvalsmigrate.Register(mg, ap)
	accessmigrate.Register(mg, ga)
	sessionsmigrate.Register(mg, s)
	speechmigrate.Register(mg, &sp.Registry)
	memoryserver.Register(srv, cfg, mh)
	memoryapp.Register(a)
	// The changes to the agent's notes held for approval, as a chat app reviews and answers them with /memory
	memoryslash.Register(sl, mh)
	runnerserver.Register(srv, cfg, rn)
	runnerapp.Register(a)
	// The services icebath keeps going and whether it is well, as /services shows them and brings them up, down or back
	runnerslash.Register(sl, cfg, rn, srv, ga, &s.Registry)
	// Whether icebath is well, as the Services screen and other programs ask it
	serverserver.Register(srv)
	accessserver.Register(srv, cfg, ga)
	accessapp.Register(a)
	accessslash.Register(sl, cfg, ga, &s.Registry)
	gatewayserver.Register(srv, cfg, gw)
	gatewayapp.Register(a)
	gatewayslash.Register(sl, gw)
	apiserver.Register(srv, ah)
	acpserver.Register(srv, eh)
	// The peers as the app, /peers and other programs reach them, the words of /peers going through the verbs the service runs on
	peersslash.Register(sl, peersserver.Register(srv, cfg, pe))
	peersapp.Register(a)
	// Whether each peer has its address and key and answers, and whether the public address is one other icebaths can use
	peersdoctor.Register(dr, pe)
	// The peers of the profile and the public address in the report of the install
	peersstatus.Register(su, pe)
	// Backups as the app, /backup, /snapshot and other programs reach them, the words of the commands going through the verbs the service
	// runs on
	backupslash.Register(sl, backupserver.Register(srv, cfg, bk))
	backupapp.Register(a)
	// What the core features keep on disk and what of it a backup holds: the settings, what every profile's folder holds, the runs, the
	// vault, what the agent remembers, the projects, the worktrees, the file checkpoints, the programs chosen, the skills, the extensions,
	// the chat apps, who may write to them and their media, the home of commands, the agent desktop, the HTTP API, the styles, the hooks,
	// the images made, the server in use, the sessions exported and set aside, and voice mode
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
	// Whether every database the features keep is whole and the backups read, in the doctor. The backups kept and the schedule, in the
	// report of the install. Backups others can read, in the audit
	backupdoctor.Register(dr, bk)
	backupstatus.Register(su, bk)
	backupsecurity.Register(au, bk)
	statecli.Register(c, st)
	stateapp.Register(a, st)
	profileserver.Register(srv, pr, &ax.Registry, &p.Registry, &t.Registry, &cr.Registry)
	// A slash line completes the @profile of a command's usage with the profiles of this icebath
	profileslash.Register(sl)
	profileapp.Register(a)
	profilecli.Register(c)
	appserver.Register(srv, cfg)
	appapp.Register(a)
	// The terminal app's own part of the doctor and of the report of the install: its shortcuts and the leader key
	appdoctor.Register(dr)
	appstatus.Register(su)
	configserver.Register(srv, cfg, &p.Registry, credentials.Lifecycle{Providers: &p.Registry, Credentials: &cr.Registry}, gw)
	configapp.Register(a)
	configcli.Register(c)
	// The API tells programs of the providers and their models what the service of the providers tells the app
	providers := providerserver.Register(srv, cfg, p, t, cr, m)
	ah.Listing(providers)
	// The report of the install says how each provider stands in the words of the service of the providers, with its accounts and keys
	providerstatus.Register(su, providers, p, cr, m)
	// The doctor judges each provider by how the service of the providers says it stands, and asks each that lists its models whether it
	// takes its key
	providerdoctor.Register(dr, providers, p, cr, m)
	// The doctor asks every online list of models the profile reads whether it answers with one, and weighs the models the settings pick
	// that the guards warn of
	modelsdoctor.Register(dr, m)
	// The report of the install says what the guards of picks ask before and what they said, the audit names the models the profile uses
	// on a tier that trains on what is sent, and the guards' warnings and answers are measured
	modelsstatus.Register(su, m)
	modelssecurity.Register(au, m)
	modelsmonitoring.Register(mo, m)
	providerapp.Register(a, cn)
	providercli.Register(c, si)
	// The sessions service heads each trajectory it exports with the definitions of the tools the session was offered
	sessionsserver.Register(srv, cfg, s, pm, &tl.Registry)
	// Flags of the launch the features add, taken out of a launch of the app and handed to what they do around it
	var given launch.Given
	// Connects the terminal to the server set for the profile and returns the connection and a line to show about it. Set by the start
	var join func(ctx context.Context, profile string, again bool) (*connect.Client, string, error)
	// Line to show about the first connection as the app opens
	var joined string
	// Runs the app, connecting again and reopening the same windows when the terminal moves to another server
	launch := func(ctx context.Context, conn *connect.Client) error {
		if err := self.Update(func(p *running.Process) { p.Purpose = running.AsWindow }); err != nil {
			log.Warn().Err(err).Msg("This terminal could not say in its record that it runs a window")
		}
		a.Say(joined)
		// The records of the process go to the log files alone while the app draws over the terminal
		defer lg.Alone()()
		return ln.Around(ctx, conn, given, func(ctx context.Context) error {
			for {
				if st.Running() == "" {
					sc.Serve(srv.Notices)
					s.Start(ctx)
					storing.Store(true)
					// Sessions the start took up before the store counted as open are found now
					pr.Worked()
				}
				err := a.Run(ctx, conn)
				again, ok := errors.AsType[*app.Reconnect](err)
				if !ok {
					return err
				}
				var said string
				if conn, said, err = join(ctx, again.Profile, true); err != nil {
					return err
				}
				a.Say(said)
			}
		})
	}
	sessionscli.Register(c, launch)
	sessionsslash.Register(sl, cfg, s)
	slashserver.Register(srv, cfg, sl)
	toolsserver.Register(srv, cfg, tl)
	// A slash line of /tools completes the tools it turns on or off, the groups and the places with those of the profile
	toolsslash.Register(sl, tl)
	toolsapp.Register(a)
	toolscli.Register(c)
	promptserver.Register(srv, cfg, pm)
	promptcli.Register(c)
	promptapp.Register(a)
	// What the scanner of injected instructions finds in what the agent reads, counted in the report of the install and told to monitoring
	promptstatus.Register(su, pm)
	promptmonitoring.Register(mo, pm)
	terminalserver.Register(srv, cfg, tm)
	terminalapp.Register(a)
	terminalcli.Register(c)
	approvalsserver.Register(srv, ap, cfg, s, tm, &tl.Registry)
	approvalscli.Register(c)
	approvalsapp.Register(a)
	sessionsapp.Register(a)
	packagesserver.Register(srv, cfg, pk)
	packagescli.Register(c)
	packagesapp.Register(a, pg)
	secretsserver.Register(srv, cfg, sc)
	secretscli.Register(c, scc)
	secretsapp.Register(a, ss)
	vaultserver.Register(srv, cfg, va)
	vaultcli.Register(c)
	vaultapp.Register(a)
	botdesktopserver.Register(srv, cfg, bd)
	botdesktopapp.Register(a)
	speechserver.Register(srv, cfg, sp, pr, ap)
	speechcli.Register(c)
	// The extensions as the app and /extensions manage them: installs, packs, validations, the doctor of those installed and the extensions
	// of projects
	extensionsslash.Register(sl, extensionsserver.Register(srv, cfg, ex, dr, dv))
	extensionsapp.Register(a, tv)
	extensionscli.Register(c)
	// icebath as made here, the app and the server its start runs on, so one made and never started has the very parts a run has
	made := &program{app: a, server: srv}
	// The extensions close after the features their code serves, so a chat app's connection and a sandbox's cleanup still reach it
	made.stop = func() error {
		return errors.Join(up.Close(), sh.Close(), rn.Close(), mh.Close(), srv.Close(), pr.Close(), tl.Close(), tm.Close(), ex.Close(),
			s.Close(), va.Close(), hk.Close(), srv.End(), nw.Close(), di.Close(), cfg.Close(), lg.Close())
	}
	// The start runs a window or a server on the program's own app and server, and lets go through the program's own stop as it returns
	made.start = func(how asked) (err error) {
		args, dir, serving, boot, picked, by := how.args, how.dir, how.serving, how.boot, how.picked, how.by
		// A process wedged after a stop signal or in its cleanup is ended anyway, the commands it started killed first and the records its
		// log holds for the secrets of their profile written
		kill := func() {
			tm.KillForeground(true)
			lg.Spill()
		}
		ln.Signaled(ctx, kill)
		// The log of a server is the log of no profile, and its terminal shows what a server's shows, of a start that fails before the logs
		// open too
		if serving {
			lg.Serves()
		}
		// This process's presence record. It and the process record close last
		var here *install.Presence
		// Ends the asking of the server of the window's profile that did not answer, nil while the terminal runs where its profile says
		var recheck context.CancelFunc
		// What the run ended with stays the error it is while nothing fails as the hosts let go, so a server's refusal is said as one
		defer func() {
			if recheck != nil {
				recheck()
			}
			ln.Cleaning(kill)
			if left := errors.Join(made.stop(), here.Close(), self.Close()); left != nil {
				err = errors.Join(err, left)
			}
		}()
		// As root in the container image, the account of the image joins the groups of what the features reach, such as a mounted Docker
		// socket, the data volume and the runtime folder are handed to it without going through a link, and this process becomes it for
		// good, before anything of it opens a store
		if err := made.server.Become(pr.Hand(boot)); err != nil {
			return err
		}
		// The defaults the image carries go into the data volume as the account, each once and never over a file there, with the sign-ins
		// ICEBATH_SIGNIN_BOOTSTRAP holds going into the default profile
		if boot.Marked {
			cfg.Seed(boot.Defaults, profile.Default)
		}
		// Shell completions are answered and gone, so they keep no record and start no work
		completing := cli.Completing(args)
		// Warnings go to the terminal's window, to stderr before a command's output, or to a server's notices and log
		told := &telling{serving: serving, app: made.app, notices: srv.Notices, mask: lg.Masked}
		cfg.Telling(func(text string) { told.tell("", text) })
		pr.Telling(told.tell)
		// An icebath of this settings folder that ended without stopping is told once, by the process that finds it. A shell completion
		// says nothing the shell would show
		if !completing {
			lg.Telling(func(text string) { told.tell("", text) })
		}
		// The process record: what this process is, its windows and their profiles, the programs it started and the acts it applied
		if !completing {
			purpose := running.AsCommand
			if serving {
				purpose = running.AsServer
			}
			program, _ := os.Executable()
			record, err := running.Join(dir, running.Process{Key: running.NewKey(), Purpose: purpose, Install: install.ID(),
				Program: fsx.Resolved(program), Version: install.Running().Version, Start: picked, Spawner: terminal.SpawnedBy()})
			if err != nil {
				return fmt.Errorf("icebath could not add its record to the process list in %s, so it can't run sessions there: %w", dir, err)
			}
			self = record
			pr.Running(self)
			tm.Running(self)
			s.Running(self)
		}
		if err := pr.Load(picked, by, os.Stderr); err != nil {
			return err
		}
		if err := self.Update(func(p *running.Process) { p.Start = cfg.Profile() }); err != nil {
			log.Warn().Err(err).Msg("The profile this process started on could not be written into its record")
		}
		// The process asks the system for the open files and the memory arenas the settings give it, before the features open their stores
		made.server.Limit()
		// The console of Windows takes UTF-8 text while the process runs, as Windows UTF-8 says, its code pages put back as it ends
		defer made.app.Console()()
		// The check that the server the profile is set to use answers waits as long as Server wait says
		st.Waiting(made.app.StartupWait)
		// The records of this process go to the log files from here, as the settings that say how are read: a record that names no profile
		// to the logs of no profile in the server, which serves every profile, to those of the profile in use in a window
		lg.Open()
		// The CPU profile, the dump at start and the memory watch the settings ask for, once the logs take what they say
		di.Start()
		// This process among the icebath processes of this user, whatever its settings folder: an update or an uninstall of another asks it
		// through its record to finish what is under way and end as a stop signal ends it, saying why as it closes
		purpose := install.Window
		if serving {
			purpose = install.Server
		}
		// What monitoring sends says whether it comes from the server or a window
		mo.As(purpose)
		// Process title for ps and top, updated when the window switches profiles
		proc.Retitle(proc.Title{Server: serving, Profile: cfg.Profile()})
		if !completing {
			var unseen error
			here, unseen = install.Present(install.Announce{Key: self.Key(), Purpose: purpose, Settings: dir, Profile: cfg.Profile(),
				Started: terminal.StartTime}, pr.Busy, end)
			if unseen != nil {
				told.tell("", unseen.Error())
			}
			// The presence record follows the profile of the window
			if !serving {
				pr.OnRecord(func(windows []running.Window) {
					if len(windows) > 0 {
						here.SetProfile(windows[0].Profile)
					}
				})
			}
			// The updates of this install settle what an earlier update left or owes, look for newer versions, and hand the other processes
			// over through this process's place in the record
			up.Attend(here)
			// An uninstall here asks the other terminals and servers to end through this process's place in the record
			others.Presence(here)
			// What an install script left the first start to finish: the completions of the user's shells and the programs the features
			// use
			sh.Start()
			// The profile is told once of the setups of other agent programs found on this computer, which /migrate brings in
			mg.Start()
		}
		// The server serves every profile: secret stores, schedules, chat apps and sessions that are not running in a terminal
		serve := func(ctx context.Context) error {
			// The server reaps the processes orphaned below it, and ends those left in its container once everything stopped
			made.server.Adopt()
			if err := self.Update(func(p *running.Process) { p.Purpose = running.AsServer }); err != nil {
				log.Warn().Err(err).Msg("This process could not say in its record that it serves")
			}
			sc.Serve(srv.Notices)
			rn.Schedules(true)
			tm.Outlive()
			ap.Serve()
			rn.Serve()
			s.Start(ctx)
			storing.Store(true)
			// Sessions the start took up before the store counted as open are found now
			pr.Worked()
			return made.server.Serve(ctx)
		}
		if serving {
			if len(args) > 1 {
				return errors.New("icebath server takes no arguments.\nUsage: icebath server")
			}
			// What the server had to tell the user and no window showed is printed as it stops
			defer sessionscli.Told(context.WithoutCancel(ctx), client.InProcess(made.server.Services, nil), os.Stderr)
			// No screen asks a server's profile what it lacks, so what icebath needs that is not set up is said in the log as it starts
			fr.Unattended(ctx)
			return serve(ctx)
		}

		// The terminal's window: its requests carry its profile, its id and whether its sessions run without asking
		window := client.NewWindow(cfg.Profile())
		window.Yolo(how.yolo)
		// A stream of the window that went quiet has its server asked whether it is well, the way the server facet asks it
		window.Pings(serverserver.Ping)
		made.app.Window(window)
		// Sets the language from the profile's setting on the server, otherwise this computer's language, otherwise English
		var spoken *lang.Language
		speak := func(ctx context.Context, conn *connect.Client) {
			local := cfg
			if st.Running() == "" && cfg.Exists(window.Profile()) {
				local = cfg.In(window.Profile())
			}
			var named string
			if value, err := app.Used(ctx, configv1connect.NewConfigServiceClient(conn), languagesconfig.Use, ""); err == nil {
				json.Unmarshal([]byte(value), &named)
			}
			id, ok := lh.Resolve(local, named)
			if !ok {
				id, ok = lh.Resolve(local, languages.Computer())
			}
			if !ok {
				id = "en"
			}
			spoken = lh.Language(local, id)
			window.Speak(spoken.ID())
			uilang.Use(spoken)
		}
		// Lets go of every session this terminal owns
		letGo := func(ctx context.Context) bool {
			own := agentv1connect.NewAgentServiceClient(client.InProcess(made.server.Services, window))
			deadline := time.Now().Add(letGoWait)
			for {
				stream, err := own.Ongoing(ctx, &agentv1.OngoingRequest{})
				if err != nil {
					return true
				}
				listed, err := stream.Receive()
				stream.Close()
				if err != nil {
					return true
				}
				watched := false
				for _, s := range listed.GetSessions() {
					_, err := own.Shut(ctx, &agentv1.ShutRequest{SessionId: s.GetSessionId(), Profile: s.GetProfile(), Idle: true})
					switch connect.CodeOf(err) {
					case connect.CodeFailedPrecondition:
						watched = true
					case connect.CodeAborted:
						return false
					}
				}
				if !watched || time.Now().After(deadline) {
					return true
				}
				select {
				case <-ctx.Done():
					return true
				case <-time.After(letGoPoll):
				}
			}
		}
		// The work under way on this terminal's own server
		underWay := func(ctx context.Context, then string) string {
			own := agentv1connect.NewAgentServiceClient(client.InProcess(made.server.Services, window))
			working, waiting, subagents := 0, 0, 0
			if stream, err := own.Ongoing(ctx, &agentv1.OngoingRequest{}); err == nil {
				listed, err := stream.Receive()
				stream.Close()
				if err == nil {
					for _, s := range listed.GetSessions() {
						switch {
						case s.GetWaiting():
							waiting++
						case s.GetBusy() && s.GetRelation() == "subagent":
							subagents++
						case s.GetBusy():
							working++
						}
					}
				}
			}
			be := func(n int) string {
				if n == 1 {
					return " is "
				}
				return " are "
			}
			var parts []string
			if working > 0 {
				parts = append(parts, strs.Count(working, "session")+be(working)+"working")
			}
			if waiting > 0 {
				parts = append(parts, strs.Count(waiting, "session")+be(waiting)+"waiting for you")
			}
			if subagents > 0 {
				parts = append(parts, strs.Count(subagents, "subagent")+be(subagents)+"running")
			}
			switch {
			case len(parts) > 0:
				return strs.And(parts) + " on this terminal's own server. Stop them or let them finish, then " + then + "."
			case pr.Busy() != "":
				// Work of no session, such as a run's script, counts too
				return "This terminal's own server is busy. Let it finish, then " + then + "."
			}
			return ""
		}
		// Why the window can't go to the profile with the server at backend
		made.app.Refusing(func(profile, backend, then string) string {
			if st.Running() != "" {
				return ""
			}
			if backend == "" {
				if saved, err := st.Backend(profile); err == nil {
					backend = saved
				}
			}
			if backend == "" {
				return ""
			}
			why := underWay(ctx, then)
			if why == "" || st.Reach(ctx, profile, backend) != nil {
				return ""
			}
			return why
		})
		// Moves this terminal to the server of its profile that did not answer before
		move := func(name, backend string) func(shown []tui.Shown) error {
			return func(shown []tui.Shown) error {
				if why := underWay(ctx, "move"); why != "" {
					return errors.New(why)
				}
				// The sessions the windows show, by the profile each runs on, which the server lists them under
				byProfile := map[string][]string{}
				for _, s := range shown {
					byProfile[s.Profile] = append(byProfile[s.Profile], s.ID)
				}
				remote := sessionsv1connect.NewSessionServiceClient(client.Remote(backend, window, cfg.In(name).Getenv))
				for profile, ids := range byProfile {
					listed, err := remote.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Profile: profile, Ids: ids,
						IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true,
						IncludePinned: true}})
					if connect.CodeOf(err) == connect.CodeNotFound || err == nil && len(listed.GetSessions()) < len(ids) {
						return errors.New("The server at " + state.Address(backend) + " does not keep the sessions open here. Close their " +
							"windows to move.")
					}
					if err != nil {
						return reached(err, backend)
					}
				}
				made.app.Reconnect(name)
				return nil
			}
		}
		join = func(ctx context.Context, name string, again bool) (*connect.Client, string, error) {
			if recheck != nil {
				recheck()
				recheck = nil
			}
			made.app.FellBack("", nil)
			backend, err := st.Backend(name)
			if err != nil {
				return nil, "", err
			}
			window.Use(name)
			conn, unreached := client.InProcess(made.server.Services, window), ""
			if backend != "" {
				if err := st.Reach(ctx, name, backend); err != nil {
					unreached = err.Error()
				} else {
					remote := client.Remote(backend, window, cfg.In(name).Getenv)
					// A terminal started from a window on that server takes that window's profile. Settle falls back to the server's
					// opening profile when the name is unknown there
					if carried := os.Getenv(config.WindowVariable); carried != "" && !again && by == config.ProfileVariable {
						window.Use(carried)
					}
					if err := window.Settle(ctx, remote); err != nil {
						unreached = reached(err, backend).Error()
						window.Use(name)
					} else {
						conn = remote
					}
				}
			}
			on := backend
			if unreached != "" {
				on = ""
			}
			// Moving from its own server to another
			held := ""
			if again && on != "" && st.Running() == "" {
				if held = underWay(ctx, "move"); held == "" && !letGo(ctx) {
					held = cmp.Or(underWay(ctx, "move"), "This terminal's own server is busy. Let it finish, then move.")
				}
				if held != "" {
					conn, on = client.InProcess(made.server.Services, window), ""
					window.Use(name)
				}
			}
			st.Connected(name, on, cmp.Or(unreached, held))
			made.app.Server(on, name)
			here.SetProfile(name)
			proc.Retitle(proc.Title{Profile: window.Profile()})
			// Schedules and chat apps run here only when the profile has no server set. A terminal that fell back leaves them to its server
			rn.Schedules(backend == "")
			speak(ctx, conn)
			// The server that kept the terminal here because of work under way answers: the bar offers the move at once
			if held != "" {
				made.app.FellBack(state.Address(backend), move(name, backend))
				made.app.Answers()
			}
			// The server that did not answer is asked again every while, one short request at a time, until it answers, the terminal moves
			// or switches profile, or quits. The bar then offers the move, which the user makes
			if unreached != "" {
				made.app.FellBack(state.Address(backend), move(name, backend))
				var watch context.Context
				watch, recheck = context.WithCancel(ctx)
				go func() {
					tick := time.NewTicker(serverRecheck)
					defer tick.Stop()
					for {
						select {
						case <-watch.Done():
							return
						case <-tick.C:
						}
						asked, done := context.WithTimeout(watch, serverAsk)
						answered := st.Reach(asked, name, backend) == nil
						done()
						if answered && watch.Err() == nil {
							made.app.Answers()
							return
						}
					}
				}()
			}
			switch {
			case held != "":
				return conn, held, nil
			case unreached != "":
				return conn, unreached + " This terminal uses its own server until that one answers again.", nil
			case again && on != "":
				return conn, "This terminal now uses the server at " + state.Address(on) + ", which " + name + " is set to use.", nil
			case again:
				return conn, name + " has no server set, so this terminal now uses its own server.", nil
			}
			return conn, "", nil
		}
		// Switches profiles
		made.app.Connecting(func(name string) bool {
			if st.Running() != "" {
				return false
			}
			backend, err := st.Backend(name)
			return err == nil && (backend != "" || st.Unreached() != "")
		})
		st.OnChange(func(name string) {
			if name == st.Profile() {
				made.app.Reconnect(name)
			}
		})

		args, given = ln.Take(args)
		conn, said, err := join(ctx, cfg.Profile(), false)
		if err != nil {
			return err
		}
		joined = said
		if launched, err := sessionscli.Launch(ctx, conn, dir, args, launch); launched {
			if err != nil && st.Unreached() != "" {
				said := err.Error()
				if failure, ok := errors.AsType[*connect.Error](err); ok {
					said = failure.Message()
				}
				return errors.New(st.Unreached() + " " + said)
			}
			return reached(err, st.Running())
		}
		told.command()
		backend := st.Running()
		if st.Unreached() != "" {
			if recheck != nil {
				recheck()
			}
			if backend, err = st.Backend(cfg.Profile()); err != nil {
				return err
			}
			conn = client.Remote(backend, window, cfg.Getenv)
			st.Connected(cfg.Profile(), backend, "")
			made.app.Server(backend, cfg.Profile())
		}
		if backend == "" {
			sc.Serve(srv.Notices)
		}
		c.Launch(ln.Flags(), given)
		c.Serve(serve)
		// A command on this process's own server knows its in-memory state ends with it
		command := lang.With(client.WithWindow(ctx, window), spoken)
		if backend == "" {
			command = cli.WithOwnServer(command)
		}
		err = c.Run(command, conn, args)
		// What the command's store had to tell the user, such as a session database set aside, is printed after the command
		sessionscli.Told(context.WithoutCancel(ctx), conn, os.Stderr)
		return reached(err, backend)
	}
	return made
}

// How often a terminal that fell back to its own server asks the server of its profile again, and how long one asking waits
const (
	serverRecheck = 30 * time.Second
	serverAsk     = 5 * time.Second
)

// How long a terminal moving to another server waits for its windows to let go of the sessions its own server runs, and how often it
// tries meanwhile
const (
	letGoWait = 5 * time.Second
	letGoPoll = 100 * time.Millisecond
)

// Routes warnings: a server adds them to its notices and log. A terminal shows them in its window, or prints them when it runs a command
type telling struct {
	serving bool
	app     *app.App
	notices *server.Notices
	// Masks the secrets of the profile in a text the terminal shows, as the log masks them, without waiting, as a warning may be told while
	// the settings hold their lock. A notice is masked as a window takes it
	mask    func(profile, text string) string
	mu      sync.Mutex
	printed bool
}

// Shows the text for the profile, or for every profile when none is named
func (t *telling) tell(profile, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if t.serving {
		t.notices.Tell(profile, text)
		log.Warn().Str("profile", profile).Msg(text)
		return
	}
	text = t.mask(profile, text)
	t.mu.Lock()
	printed := t.printed
	t.mu.Unlock()
	if printed {
		fmt.Fprintln(os.Stderr, "⚠ "+text)
		return
	}
	t.app.Say(text)
}

// Prints the warnings held so far and switches to printing the next ones
func (t *telling) command() {
	t.mu.Lock()
	t.printed = true
	t.mu.Unlock()
	for _, text := range t.app.Unsaid() {
		fmt.Fprintln(os.Stderr, "⚠ "+text)
	}
}

func ownedSessions(s *sessions.Sessions, profile string) []*sessionsv1.Session {
	ctx, cancel := context.WithTimeout(context.Background(), ownedWait)
	defer cancel()
	var out []*sessionsv1.Session
	seen := map[string]bool{}
	for name, store := range s.Registry.Stores() {
		owned, err := store.Owned(ctx, profile)
		if err != nil {
			log.Debug().Str("storage", name).Err(err).Msg("The sessions live processes run could not be listed")
			continue
		}
		for _, session := range owned {
			if !seen[session.GetId()] {
				seen[session.GetId()] = true
				out = append(out, session)
			}
		}
	}
	return out
}

// Longest wait for the session stores to list owned sessions
const ownedWait = 5 * time.Second

// Failure of a command run against the server the profile is set to use, said in words when that server could not be reached or refused its
// password. The app opens on icebath's own server meanwhile, so /server is the way out
func reached(err error, backend string) error {
	if err == nil || backend == "" {
		return err
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Errorf("icebath can't reach the server at %s. Start icebath server on that computer, or open icebath and change the "+
			"server in /server.", state.Address(backend))
	}
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeUnauthenticated &&
		strings.HasPrefix(failure.Message(), "HTTP status 401") {
		return fmt.Errorf("The server at %s refused the password. Copy the password from that computer's Server page into /server here.",
			state.Address(backend))
	}
	return err
}
