package icebath

import (
	"context"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	pausev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	diskcleanupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/diskcleanup/v1/diskcleanupv1connect"
	hooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1/kanbanv1connect"
	langfusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
	llamacppv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/llamacpp/v1/llamacppv1connect"
	loopsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/loops/v1/loopsv1connect"
	nemorelayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
	securityguidancev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	remotev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
	runnerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	trajectoriesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
)

// FollowPause follows the emergency stops of the server the client reaches as they affect req's profile, the window's when req names none
// (PauseService.Watch). It hands each the stops as the follow starts and again each time a stop is set or lifted or the suspended work
// changes. A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its first
// answer is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowPause(ctx context.Context, req *pausev1.GetRequest, each func(*pausev1.GetResponse),
	opts FollowOptions) *Answers[pausev1.GetResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[pausev1.GetRequest, pausev1.GetResponse](pausev1connect.NewPauseServiceClient(c.conn).Watch), req, each,
		answerCourse[pausev1.GetResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowUnattendedRuns follows the unattended runs of req's profile, the window's when req names none, in every icebath process of the
// settings folder (RunnerService.Watch): the runs that are active and the ones that ended lately. It hands each the runs as the follow
// starts and again each time a run is queued, starts, changes session, delivers, retries, is dropped or ends. A stream that broke opens
// again after the pause, and at once after a move or when the window switches profile, and its first answer is handed over only when it
// differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowUnattendedRuns(ctx context.Context, req *runnerv1.ListRequest, each func(*runnerv1.ListResponse),
	opts FollowOptions) *Answers[runnerv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[runnerv1.ListRequest, runnerv1.ListResponse](runnerv1connect.NewRunnerServiceClient(c.conn).Watch), req,
		each, answerCourse[runnerv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowBackgroundServices follows the background services of the server the client reaches and of the other icebath processes of its
// settings folder (RunnerService.WatchServices). It hands each the services as the follow starts and again each time one starts, stops,
// becomes ready or unready or fails, or a process starts or exits. A stream that broke opens again after the pause, and at once after a
// move, and its first answer is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final
// code (FinalCodes).
func (c *Client) FollowBackgroundServices(ctx context.Context, req *runnerv1.ServicesRequest, each func(*runnerv1.ServicesResponse),
	opts FollowOptions) *Answers[runnerv1.ServicesResponse] {
	runner := runnerv1connect.NewRunnerServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[runnerv1.ServicesRequest, runnerv1.ServicesResponse](runner.WatchServices), orNew(req), each,
		answerCourse[runnerv1.ServicesResponse]{}, opts)
}

// FollowChatAppConnections follows the chat apps of req's profile, the window's when req names none, with the state of each connection
// (GatewayService.Watch). It hands each the apps as the follow starts and again each time a connection comes up, fails, is retried or
// dropped, an app asks the person for something, a setting of the profile is written, or a failing app passes the reconnect alert time.
// A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its first answer
// is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowChatAppConnections(ctx context.Context, req *gatewayv1.ListRequest, each func(*gatewayv1.ListResponse),
	opts FollowOptions) *Answers[gatewayv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[gatewayv1.ListRequest, gatewayv1.ListResponse](gatewayv1connect.NewGatewayServiceClient(c.conn).Watch),
		req, each, answerCourse[gatewayv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowSetup follows the first-run setup of req's profile, the window's when req names none, as the window sees it (SetupService.Watch).
// It hands each the state as the follow starts and again each time it changes, and a state with StateResponse.ended set each time a run
// ends in any window, which it hands over even when the state looks as before. A stream that broke opens again after the pause, and at
// once after a move or when the window switches profile, and its first state is handed over only when it differs from the last one,
// leaving aside how a run ended. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowSetup(ctx context.Context, req *setupv1.WatchRequest, each func(*setupv1.StateResponse),
	opts FollowOptions) *Answers[setupv1.StateResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[setupv1.WatchRequest, setupv1.StateResponse](setupv1connect.NewSetupServiceClient(c.conn).Watch), req,
		each, answerCourse[setupv1.StateResponse]{same: func(last, msg *setupv1.StateResponse) bool {
			if msg.GetEnded() != "" {
				return false
			}
			held := proto.CloneOf(last)
			held.Ended = ""
			return proto.Equal(held, msg)
		}}, c.tracking(req.GetProfile(), opts))
}

// FollowChatApps follows the chat apps req's profile, the window's when req names none, can connect, with their setup status, and the
// catalog chat apps an install would add (ChatAppsService.Watch). It hands each the list as the follow starts and again each time what it
// shows changes, which ChatAppsResponse.signature tells. A stream that broke opens again after the pause, and at once after a move or
// when the window switches profile, and its first list is handed over only when its signature differs. The follower ends when ctx ends,
// when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowChatApps(ctx context.Context, req *setupv1.ChatAppsRequest, each func(*setupv1.ChatAppsResponse),
	opts FollowOptions) *Answers[setupv1.ChatAppsResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[setupv1.ChatAppsRequest, setupv1.ChatAppsResponse](setupv1connect.NewChatAppsServiceClient(c.conn).Watch),
		req, each, answerCourse[setupv1.ChatAppsResponse]{same: func(last, msg *setupv1.ChatAppsResponse) bool {
			if msg.GetSignature() == "" {
				return proto.Equal(last, msg)
			}
			return last.GetSignature() == msg.GetSignature()
		}}, c.tracking(req.GetProfile(), opts))
}

// FollowSavedServer follows the server the clients of req's profile, the window's when req names none, use on the computer of the server
// the client reaches (RemoteService.Watch). It hands each the saved server as the follow starts and again each time it changes, whichever
// program changed it. A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and
// its first answer is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code
// (FinalCodes).
func (c *Client) FollowSavedServer(ctx context.Context, req *remotev1.GetRequest, each func(*remotev1.GetResponse),
	opts FollowOptions) *Answers[remotev1.GetResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[remotev1.GetRequest, remotev1.GetResponse](remotev1connect.NewRemoteServiceClient(c.conn).Watch), req, each,
		answerCourse[remotev1.GetResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowBotDesktop follows the agent desktop of req's profile, the window's when req names none, with the actions that apply for req's
// viewer, the window when req names none (DesktopService.Watch). It hands each the desktop's state as the follow starts and again after
// every change to the desktop or to its control lease. A stream that broke or that the server ended opens again after the pause, and at
// once after a move or when the window switches profile, and its first state is handed over only when it differs. The follower ends
// when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowBotDesktop(ctx context.Context, req *botdesktopv1.WatchRequest, each func(*botdesktopv1.Screen),
	opts FollowOptions) *Answers[botdesktopv1.Screen] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[botdesktopv1.WatchRequest, botdesktopv1.Screen](botdesktopv1connect.NewDesktopServiceClient(c.conn).Watch),
		req, each, answerCourse[botdesktopv1.Screen]{}, c.tracking(req.GetProfile(), opts))
}

// FollowHooks follows the shell hooks, webhooks and hook folders of req's profile, the window's when req names none (HooksService.Watch).
// It hands each the listing as the follow starts and again each time it changes: a setting edit, an allowlist write, an approval, a
// changed hook script or HOOK.yaml, a hook folder appearing or going, or a hook run recorded. A stream that broke opens again after the
// pause, and at once after a move or when the window switches profile, and its first listing is handed over only when it differs. The
// follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowHooks(ctx context.Context, req *hooksv1.ListRequest, each func(*hooksv1.ListResponse),
	opts FollowOptions) *Answers[hooksv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[hooksv1.ListRequest, hooksv1.ListResponse](hooksv1connect.NewHooksServiceClient(c.conn).Watch), req, each,
		answerCourse[hooksv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowBatches follows the batches of req's profile, the window's when req names none, in every icebath process of the settings folder,
// with the toolset distributions and the default batch options (BatchService.Watch). It hands each the answer as the follow starts and
// again each time a batch starts, saves its progress, begins or ends a row, ends or is removed, or a setting changes. A stream that broke
// opens again after the pause, and at once after a move or when the window switches profile, and its first answer is handed over only
// when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowBatches(ctx context.Context, req *batchv1.ListRequest, each func(*batchv1.ListResponse),
	opts FollowOptions) *Answers[batchv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[batchv1.ListRequest, batchv1.ListResponse](batchv1connect.NewBatchServiceClient(c.conn).Watch), req, each,
		answerCourse[batchv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowNemoRelay follows the NeMo Relay plugin runtime of req's profile, the window's when req names none (NemoRelayService.Watch). It
// hands each the runtime's state as the follow starts and again each time it changes, at most once a second: a phase, a failure, a call,
// a session scope, a plugin event, the runtime's Python environment, the plugins file or a nemo_relay setting. A stream that broke opens
// again after the pause, and at once after a move or when the window switches profile, and its first state is handed over only when it
// differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowNemoRelay(ctx context.Context, req *nemorelayv1.ProfileRequest, each func(*nemorelayv1.StatusResponse),
	opts FollowOptions) *Answers[nemorelayv1.StatusResponse] {
	req = orNew(req)
	relay := nemorelayv1connect.NewNemoRelayServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[nemorelayv1.ProfileRequest, nemorelayv1.StatusResponse](relay.Watch), req, each,
		answerCourse[nemorelayv1.StatusResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowLangfuse follows the trace export to Langfuse of req's profile, the window's when req names none (LangfuseService.Watch). It hands
// each the export's state as the follow starts and again each time it changes, at most once a second: a batch sent, refused, dropped,
// retried or spooled, an observation queued, a traced turn, subagent or helper call that opens or closes, the export service starting or
// stopping, or a langfuse setting. A stream that broke opens again after the pause, and at once after a move or when the window switches
// profile, and its first state is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a
// final code (FinalCodes).
func (c *Client) FollowLangfuse(ctx context.Context, req *langfusev1.ProfileRequest, each func(*langfusev1.StatusResponse),
	opts FollowOptions) *Answers[langfusev1.StatusResponse] {
	req = orNew(req)
	langfuse := langfusev1connect.NewLangfuseServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[langfusev1.ProfileRequest, langfusev1.StatusResponse](langfuse.Watch), req, each,
		answerCourse[langfusev1.StatusResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowLocalModels follows the overview of the local models of the server's computer as req's profile, the window's when req names none,
// sees them (LocalModelsService.WatchOverview): the hardware, the engine ladder, the local model server, the models and the background
// jobs. It hands each the overview as the follow starts and again each time it changes: a job, the local model server, a model, an
// engine, supervision or a setting. A stream that broke opens again after the pause, and at once after a move or when the window
// switches profile, and its first overview is handed over only when it differs. The follower ends when ctx ends, when the client closes,
// or on a final code (FinalCodes).
func (c *Client) FollowLocalModels(ctx context.Context, req *llamacppv1.OverviewRequest, each func(*llamacppv1.OverviewResponse),
	opts FollowOptions) *Answers[llamacppv1.OverviewResponse] {
	req = orNew(req)
	return wholeAnswers(ctx,
		Opens[llamacppv1.OverviewRequest, llamacppv1.OverviewResponse](llamacppv1connect.NewLocalModelsServiceClient(c.conn).WatchOverview), req,
		each, answerCourse[llamacppv1.OverviewResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowModelCatalog follows the catalog of models the server's computer can run, with how each fits its hardware, as req's profile, the
// window's when req names none, sees it (LocalModelsService.WatchCatalog). It hands each the catalog as the follow starts and again each
// time it changes: a refresh, a model downloaded or deleted, an engine, the local model server, a measured speed, a learned architecture
// or a setting. A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its
// first catalog is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code
// (FinalCodes).
func (c *Client) FollowModelCatalog(ctx context.Context, req *llamacppv1.CatalogRequest, each func(*llamacppv1.CatalogResponse),
	opts FollowOptions) *Answers[llamacppv1.CatalogResponse] {
	req = orNew(req)
	return wholeAnswers(ctx,
		Opens[llamacppv1.CatalogRequest, llamacppv1.CatalogResponse](llamacppv1connect.NewLocalModelsServiceClient(c.conn).WatchCatalog), req,
		each, answerCourse[llamacppv1.CatalogResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowModelJobs follows the background jobs of the local models of the server's computer, the active ones and those that ended
// lately (LocalModelsService.WatchJobs). It hands each the jobs as the follow starts and again each time a job starts, moves, pauses or
// ends. A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its first
// answer is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowModelJobs(ctx context.Context, req *llamacppv1.JobsRequest, each func(*llamacppv1.JobsResponse),
	opts FollowOptions) *Answers[llamacppv1.JobsResponse] {
	req = orNew(req)
	models := llamacppv1connect.NewLocalModelsServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[llamacppv1.JobsRequest, llamacppv1.JobsResponse](models.WatchJobs), req, each,
		answerCourse[llamacppv1.JobsResponse]{}, c.tracking(req.GetProfile(), opts))
}

// modelJobRunning is the state of a local models job that has not ended (llamacppv1.Job.state).
const modelJobRunning = "running"

// FollowModelJob follows the local models job req names (LocalModelsService.Follow). It hands each the job as the follow starts and again
// each time it changes, until the job is done, failed or paused, and then ends with no error. A stream that broke, or ended while the job
// still ran, opens again after the pause, and at once after a move or when the window switches profile, and its first state of the job
// is handed over only when it differs. A server that does not hold the job, as after a restart or on the server a move led to, ends the
// follower with NotFound. It also ends when ctx ends, when the client closes, or on another final code (FinalCodes).
func (c *Client) FollowModelJob(ctx context.Context, req *llamacppv1.JobRequest, each func(*llamacppv1.Job),
	opts FollowOptions) *Answers[llamacppv1.Job] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[llamacppv1.JobRequest, llamacppv1.Job](llamacppv1connect.NewLocalModelsServiceClient(c.conn).Follow), req,
		each, answerCourse[llamacppv1.Job]{ended: func(last *llamacppv1.Job, err error) After {
			if err == nil && last.GetState() != modelJobRunning {
				return AfterDone
			}
			return AfterPause
		}}, c.tracking(req.GetProfile(), opts))
}

// FollowCron follows the scheduled jobs of req's profile, the window's when req names none, with their incidents and suggestions
// (CronService.Watch). It hands each the jobs as the follow starts and again each time a job is created, changed, paused, resumed,
// removed, starts or ends a run, an incident opens, alerts or closes, a provider limit delays a job, a suggestion is made, accepted or
// dismissed, the job settings, the chat apps or the health of the job store change, or the passing of time moves a run time. A stream
// that broke opens again after the pause, and at once after a move or when the window switches profile, and its first answer is handed
// over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowCron(ctx context.Context, req *cronv1.ListRequest, each func(*cronv1.ListResponse),
	opts FollowOptions) *Answers[cronv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[cronv1.ListRequest, cronv1.ListResponse](cronv1connect.NewCronServiceClient(c.conn).Watch), req, each,
		answerCourse[cronv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowDiskCleanup follows the paths disk cleanup tracks for req's profile, the window's when req names none, with what the next run
// deletes and what it asks about (DiskCleanupService.Watch). It hands each the status as the follow starts and again each time it
// changes: the tracking record is written, a cleanup run starts or ends, a disk_cleanup setting changes, a tracked path changes on disk
// or grows a day older. A stream that broke opens again after the pause, and at once after a move or when the window switches profile,
// and its first status is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code
// (FinalCodes).
func (c *Client) FollowDiskCleanup(ctx context.Context, req *diskcleanupv1.StatusRequest, each func(*diskcleanupv1.StatusResponse),
	opts FollowOptions) *Answers[diskcleanupv1.StatusResponse] {
	req = orNew(req)
	return wholeAnswers(ctx,
		Opens[diskcleanupv1.StatusRequest, diskcleanupv1.StatusResponse](diskcleanupv1connect.NewDiskCleanupServiceClient(c.conn).Watch), req,
		each, answerCourse[diskcleanupv1.StatusResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowBoards follows the kanban boards of req's profile, the window's when req names none (KanbanService.WatchBoards). It hands each the
// boards as the follow starts and again each time a board is made, changed, archived or deleted, its task counts change, another board
// becomes the active one, or a linked project is renamed, whichever icebath process made the change. A stream that broke opens again
// after the pause, and at once after a move or when the window switches profile, and its first list is handed over only when it
// differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowBoards(ctx context.Context, req *kanbanv1.BoardsRequest, each func(*kanbanv1.BoardsResponse),
	opts FollowOptions) *Answers[kanbanv1.BoardsResponse] {
	req = orNew(req)
	kanban := kanbanv1connect.NewKanbanServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[kanbanv1.BoardsRequest, kanbanv1.BoardsResponse](kanban.WatchBoards), req, each,
		answerCourse[kanbanv1.BoardsResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowWebhooks follows the webhooks of req's profile, the window's when req names none, with their listener (WebhooksService.Watch). It
// hands each the webhooks as the follow starts and again each time a webhook is saved, renamed, turned on or off, rotated, renewed or
// removed, the listener starts or stops, an icebath process starts or stops serving the profile's events, the webhook settings, the chat
// apps, the scheduled jobs or a kind's subscriptions change, or a rotated secret's overlap ends. A stream that broke opens again after
// the pause, and at once after a move or when the window switches profile, and its first answer is handed over only when it differs.
// The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowWebhooks(ctx context.Context, req *webhooksv1.ListRequest, each func(*webhooksv1.ListResponse),
	opts FollowOptions) *Answers[webhooksv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[webhooksv1.ListRequest, webhooksv1.ListResponse](webhooksv1connect.NewWebhooksServiceClient(c.conn).Watch),
		req, each, answerCourse[webhooksv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowWebhookDeliveries follows the recent deliveries of the webhooks of req's profile, the window's when req names none, or of the one
// webhook req names (WebhooksService.WatchDeliveries). It hands each the deliveries as the follow starts and again each time an event
// arrives, is refused, coalesced, held, run or delivered, or deliveries are cleared with a removed webhook or moved with a renamed one.
// A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its first answer
// is handed over only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowWebhookDeliveries(ctx context.Context, req *webhooksv1.DeliveriesRequest, each func(*webhooksv1.DeliveriesResponse),
	opts FollowOptions) *Answers[webhooksv1.DeliveriesResponse] {
	req = orNew(req)
	return wholeAnswers(ctx,
		Opens[webhooksv1.DeliveriesRequest, webhooksv1.DeliveriesResponse](webhooksv1connect.NewWebhooksServiceClient(c.conn).WatchDeliveries),
		req, each, answerCourse[webhooksv1.DeliveriesResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowSecurityGuidance follows the security guidance of req's profile, the window's when req names none, which checks the agent's writes
// (SecurityGuidanceService.Watch). It hands each the status as the follow starts and again each time a security_guidance setting, an
// environment variable that overrides one, or a match count changes. A stream that broke opens again after the pause, and at once after
// a move or when the window switches profile, and its first status is handed over only when it differs. The follower ends when ctx ends,
// when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowSecurityGuidance(ctx context.Context, req *securityguidancev1.StatusRequest,
	each func(*securityguidancev1.StatusResponse), opts FollowOptions) *Answers[securityguidancev1.StatusResponse] {
	req = orNew(req)
	guidance := securityguidancev1connect.NewSecurityGuidanceServiceClient(c.conn)
	return wholeAnswers(ctx, Opens[securityguidancev1.StatusRequest, securityguidancev1.StatusResponse](guidance.Watch), req, each,
		answerCourse[securityguidancev1.StatusResponse]{}, c.tracking(req.GetProfile(), opts))
}

// FollowTeamsPipeline follows the Teams meeting summaries pipeline of req's profile, the window's when req names none, with the jobs req
// asks for (TeamsPipelineService.Watch). It hands each the pipeline's state and jobs as the follow starts and again each time a meeting
// job changes in any icebath process, a Microsoft Graph subscription changes, the Teams meetings service starts or stops, or a setting
// changes. A stream that broke opens again after the pause, and at once after a move or when the window switches profile, and its first
// answer is handed over only when it differs. A request that names a job status no job can have ends the follower with InvalidArgument,
// and so do ctx ending, the client closing, and the other final codes (FinalCodes).
func (c *Client) FollowTeamsPipeline(ctx context.Context, req *teamspipelinev1.JobsRequest, each func(*teamspipelinev1.WatchResponse),
	opts FollowOptions) *Answers[teamspipelinev1.WatchResponse] {
	req = orNew(req)
	return wholeAnswers(ctx,
		Opens[teamspipelinev1.JobsRequest, teamspipelinev1.WatchResponse](teamspipelinev1connect.NewTeamsPipelineServiceClient(c.conn).Watch),
		req, each, answerCourse[teamspipelinev1.WatchResponse]{}, finals(c.tracking(req.GetProfile(), opts), connect.CodeInvalidArgument))
}

// FollowLoops follows the loops and idle heartbeats of the sessions of req's profile, the window's when req names none, in every icebath
// process of the settings folder (LoopsService.Watch). It hands each the entries as the follow starts and again each time one is set,
// wakes, finishes a wakeup, pauses, resumes or stops, a setting changes, or a scheduled wakeup comes due, and the entries last read with
// ListResponse.problem set while the loops file cannot be read. A stream that broke, or that a loops file it cannot read refused at its
// start, opens again after the pause, and at once after a move or when the window switches profile, and its first answer is handed over
// only when it differs. The follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowLoops(ctx context.Context, req *loopsv1.ListRequest, each func(*loopsv1.ListResponse),
	opts FollowOptions) *Answers[loopsv1.ListResponse] {
	req = orNew(req)
	return wholeAnswers(ctx, Opens[loopsv1.ListRequest, loopsv1.ListResponse](loopsv1connect.NewLoopsServiceClient(c.conn).Watch), req, each,
		answerCourse[loopsv1.ListResponse]{}, c.tracking(req.GetProfile(), opts))
}

// UpdateKind says what an UpdateNotice reports. The values are the server's own (UpdateService.Watch), and a kind this package does not
// name reaches a program as the server sent it.
type UpdateKind string

const (
	// UpdateOffered says a newer version of icebath is available: Version names it and Text says how to install it
	UpdateOffered UpdateKind = "offered"
	// UpdateStarted says an update of the installation began in the server's process: Version names the version it installs
	UpdateStarted UpdateKind = "started"
	// UpdateStep says a step of the running update completed or warned, which is progress
	UpdateStep UpdateKind = "step"
	// UpdateStatus says where the running update stands, such as how much of a download arrived, which replaces the status before it and
	// is progress
	UpdateStatus UpdateKind = "status"
	// UpdateChanged says the new program is in place on disk
	UpdateChanged UpdateKind = "changed"
	// UpdateDone says the update finished
	UpdateDone UpdateKind = "done"
	// UpdateFailed says the update failed: Text says why
	UpdateFailed UpdateKind = "failed"
	// UpdateHeard says the update another process runs asks something of the server's process, such as to stop by Until
	UpdateHeard UpdateKind = "heard"
	// UpdateCompleted says the tasks an update left to the new program completed when it first ran
	UpdateCompleted UpdateKind = "completed"
	// UpdateNone says nothing stands: the first message of a stream when no newer version is known (or, for mine, no notice of another
	// process stands), and the retraction of an offer that is gone. FollowUpdates keeps it as state and never hands it to notices
	UpdateNone UpdateKind = "none"
)

// UpdateNotice is one event of an update of the icebath installation the server runs from (UpdateService.Watch). It is data: a program
// decides whether and how to show it.
type UpdateNotice struct {
	// Kind says what the notice reports
	Kind UpdateKind
	// Text is the server's sentence about it, empty when it has none
	Text string
	// Version is the version of icebath the notice is about, empty when it names none
	Version string
	// Update is the ID of the update the notice belongs to, as UpdateService.Receipt takes it, empty when it belongs to none
	Update string
	// Until is the deadline the notice names, such as when the update stops the server's process, zero when it names none
	Until time.Time
	// At is when it happened, zero when the server did not say
	At time.Time
}

// Progress reports whether the notice is progress of a running update (UpdateStep, UpdateStatus), which FollowUpdates hands to its
// progress callback and never to its notices.
func (n UpdateNotice) Progress() bool {
	return n.Kind == UpdateStep || n.Kind == UpdateStatus
}

// Updates is a follower of the update events of the server the client reaches (FollowUpdates). It keeps the offer of a newer version that
// stands, which the server withdraws with an UpdateNone message once it is gone.
type Updates struct {
	*Follower
	mu      sync.Mutex
	offer   UpdateNotice
	offered bool
	// changed is closed and replaced each time the standing offer changes
	changed chan struct{}
}

// Offered returns the offer of a newer version that stands, and whether one stands: the last one the follower handed over, until the
// server said nothing stands any more, as after the update installed it. It may be called from any goroutine, the program's callbacks
// included.
func (u *Updates) Offered() (UpdateNotice, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.offer, u.offered
}

// Standing returns what is closed the next time the standing offer changes: a newer version offered, or the offer gone, after which a
// program reads Offered again and stops showing an offer that no longer stands.
func (u *Updates) Standing() <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.changed
}

// stand sets the standing offer, none when offered is not set, and tells whoever waits on Standing.
func (u *Updates) stand(offer UpdateNotice, offered bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.offer, u.offered = offer, offered
	close(u.changed)
	u.changed = make(chan struct{})
}

// FollowUpdates follows the update events of the server the client reaches (UpdateService.Watch with req: mine asks for the notices the
// update another process runs sends the server's own process, and nothing else). It hands notices each event as it happens, but for
// progress of a running update (UpdateNotice.Progress), which goes to progress, and which a nil progress drops. A stream sends what still
// stands when it opens: the newer version the last check found, or for mine the notice another process stands by, and a "none" message
// when nothing stands, which the follower keeps as state (Offered reports no offer after it, and Standing tells it) and never hands to
// notices. A later check that finds the offer gone sends "none" too. The follower hands each offered version once while it stands, so
// the offer a stream sends again after a break or on the server a move led to is not handed again, and neither is the standing notice of
// another process a mine stream sends again, nor a notice of another process with no words. A stream that broke opens again after the
// pause, and at once after a move. The follower ends when ctx ends, when the client closes, or on a final code, such as a server that
// has no update stream (FinalCodes).
func (c *Client) FollowUpdates(ctx context.Context, req *updatev1.WatchRequest, notices, progress func(UpdateNotice),
	opts FollowOptions) *Updates {
	req = orNew(req)
	u := &Updates{changed: make(chan struct{})}
	offered := map[string]bool{}
	var heard UpdateNotice
	u.Follower = Follow(ctx, Course[updatev1.WatchRequest, updatev1.WatchResponse]{
		Open:    Opens[updatev1.WatchRequest, updatev1.WatchResponse](updatev1connect.NewUpdateServiceClient(c.conn).Watch),
		Request: func(Opening) *updatev1.WatchRequest { return req },
		Take: func(msg *updatev1.WatchResponse) bool {
			notice := noticeOf(msg)
			switch {
			case notice.Progress():
				if progress != nil {
					progress(notice)
				}
				return true
			case notice.Kind == UpdateOffered:
				if offered[notice.Version] {
					return false
				}
				offered[notice.Version] = true
				u.stand(notice, true)
			case notice.Kind == UpdateHeard:
				if notice.Text == "" || notice.Text == heard.Text && notice.Until.Equal(heard.Until) {
					return false
				}
				heard = notice
			case notice.Kind == UpdateNone:
				// Nothing stands: an offer handed over before is gone, or the notice of another process ended. A version offered
				// again later stands again and is handed over again.
				_, standing := u.Offered()
				fresh := standing || heard.Text != ""
				if standing {
					u.stand(UpdateNotice{}, false)
				}
				clear(offered)
				heard = UpdateNotice{}
				return fresh
			}
			if notices != nil {
				notices(notice)
			}
			return true
		},
	}, opts)
	return u
}

// noticeOf returns the notice msg carries.
func noticeOf(msg *updatev1.WatchResponse) UpdateNotice {
	return UpdateNotice{Kind: UpdateKind(msg.GetKind()), Text: msg.GetText(), Version: msg.GetVersion(), Update: msg.GetUpdate(),
		Until: stampOf(msg.GetUntil()), At: stampOf(msg.GetAt())}
}

// stampOf returns the time at holds, zero for none and for the zero time.
func stampOf(at *timestamppb.Timestamp) time.Time {
	if at == nil || at.AsTime().IsZero() {
		return time.Time{}
	}
	return at.AsTime()
}

// ListKind says what a ListChange reports.
type ListKind string

const (
	// ListReplaced says the whole list arrived: as the follow starts, and again when a stream opened after a break, a move or a switch of
	// the window's profile listed items that differ from those the program holds. Items replaces what the program holds
	ListReplaced ListKind = "replaced"
	// ListChanged says one item was added or changed: Item is the item as it stands
	ListChanged ListKind = "changed"
	// ListRemoved says one item left the list: Item is the item as it was last
	ListRemoved ListKind = "removed"
)

// ListChange is one change of a list a follower keeps in step with a server.
type ListChange[T any] struct {
	// Kind says what changed
	Kind ListKind
	// Items is the whole list on ListReplaced, in the order the follower keeps it
	Items []*T
	// ID names the item that changed or left, on ListChanged and ListRemoved, as the follower's method names IDs
	ID string
	// Item is the item that changed, on ListChanged, and the item that left, on ListRemoved
	Item *T
}

// roster is a list kept in step with a stream that sends every item when it opens, then a marker that says the list is whole, then each
// change as it happens. It keeps the items by ID in the server's order, and holds the items a stream that opened again sends apart until
// their marker, when they replace what it kept, so an item that left while the stream was down does not survive.
type roster[T any] struct {
	// id returns the ID of an item
	id func(*T) string
	// first puts an item that arrives after the list was whole before the others, for a list the server keeps newest first
	first bool
	mu    sync.Mutex
	items map[string]*T
	order []string
	// whole is set once a list arrived whole
	whole bool
	// filling is set while the open stream sends its list, which next holds in its order
	filling   bool
	next      map[string]*T
	nextOrder []string
}

// newRoster returns an empty roster of items with IDs id gives, which keeps new items first when first is set.
func newRoster[T any](id func(*T) string, first bool) *roster[T] {
	return &roster[T]{id: id, first: first, items: map[string]*T{}}
}

// begin starts the list the stream about to open sends.
func (r *roster[T]) begin() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.filling, r.next, r.nextOrder = true, map[string]*T{}, nil
}

// item takes an item the stream sent, and returns the change the program is told and whether there is one: none while the stream sends
// its list, and none for an item equal to the one kept.
func (r *roster[T]) item(item *T) (ListChange[T], bool) {
	id := r.id(item)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.filling {
		if _, ok := r.next[id]; !ok {
			r.nextOrder = append(r.nextOrder, id)
		}
		r.next[id] = item
		return ListChange[T]{}, false
	}
	held, ok := r.items[id]
	if ok && proto.Equal(any(held).(proto.Message), any(item).(proto.Message)) {
		return ListChange[T]{}, false
	}
	r.items[id] = item
	switch {
	case ok:
	case r.first:
		r.order = slices.Insert(r.order, 0, id)
	default:
		r.order = append(r.order, id)
	}
	return ListChange[T]{Kind: ListChanged, ID: id, Item: item}, true
}

// removed takes the removal of the item id the stream sent, with the item as the server held it last, nil when it sent the ID only, and
// returns the change the program is told and whether there is one: none while the stream sends its list, and none for an item not kept.
func (r *roster[T]) removed(id string, last *T) (ListChange[T], bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.filling {
		delete(r.next, id)
		r.nextOrder = slices.DeleteFunc(r.nextOrder, func(each string) bool { return each == id })
		return ListChange[T]{}, false
	}
	held, ok := r.items[id]
	if !ok {
		return ListChange[T]{}, false
	}
	delete(r.items, id)
	r.order = slices.DeleteFunc(r.order, func(each string) bool { return each == id })
	if last == nil {
		last = held
	}
	return ListChange[T]{Kind: ListRemoved, ID: id, Item: last}, true
}

// listed takes the marker that the list the stream sent is whole, and returns the change the program is told and whether there is one:
// the list replaces what was kept, and the program is told so when the list is the first or differs from what was kept.
func (r *roster[T]) listed() (ListChange[T], bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.filling {
		return ListChange[T]{}, false
	}
	same := r.whole && slices.Equal(r.order, r.nextOrder)
	for id, item := range r.next {
		if !same {
			break
		}
		same = proto.Equal(any(r.items[id]).(proto.Message), any(item).(proto.Message))
	}
	r.filling, r.whole = false, true
	r.items, r.order, r.next, r.nextOrder = r.next, r.nextOrder, nil, nil
	if same {
		return ListChange[T]{}, false
	}
	return ListChange[T]{Kind: ListReplaced, Items: r.listLocked()}, true
}

// list returns the items kept, in order.
func (r *roster[T]) list() []*T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listLocked()
}

// listLocked returns the items kept, in order. The caller holds r.mu.
func (r *roster[T]) listLocked() []*T {
	out := make([]*T, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.items[id])
	}
	return out
}

// get returns the item id names, nil when none is kept.
func (r *roster[T]) get(id string) *T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.items[id]
}

// complete reports whether a list arrived whole.
func (r *roster[T]) complete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.whole
}

// passChange hands change to each, which may be nil, when there is one, and reports whether there was.
func passChange[T any](each func(ListChange[T]), change ListChange[T], ok bool) bool {
	if ok && each != nil {
		each(change)
	}
	return ok
}

// Listing is a follower that keeps a list in step with a server stream that sends every item when it opens, then a marker that says the
// list is whole, then each change as it happens. It keeps the items by ID. A stream opened again after a break, a move or a switch of
// the window's profile sends the whole list again: the follower holds it apart until its marker and then replaces what it kept, so no
// item that left meanwhile survives, and it tells the program ListReplaced only when the new list differs. Every change of an item
// reaches the program once.
type Listing[T any] struct {
	*Follower
	r *roster[T]
}

// Items returns the items the follower keeps, in the server's order. It may be called from any goroutine, the program's callback
// included.
func (l *Listing[T]) Items() []*T {
	return l.r.list()
}

// Item returns the item the follower keeps under id, as ListChange.ID names it, nil when it keeps none.
func (l *Listing[T]) Item(id string) *T {
	return l.r.get(id)
}

// Listed reports whether the whole list arrived, so Items holds what the server lists and not only what arrived so far.
func (l *Listing[T]) Listed() bool {
	return l.r.complete()
}

// peerRunID returns the ID a follower of peer runs keeps run under: its target and its run ID on the peer, joined by a NUL character.
func peerRunID(run *peersv1.StartedRun) string {
	return run.GetTarget() + "\x00" + run.GetRun()
}

// FollowPeerRuns follows the runs the server started on peers for req's profile, the window's when req names none, or only those sent to
// req's target (PeersService.Watch). It keeps them newest first, and a run's ID is its target and its run ID on the peer joined by a NUL
// character. It hands each ListReplaced with every run once the stream listed them, then ListChanged for each run that starts or whose
// kept record changes, and ListRemoved with the run's last record for each run the profile no longer keeps. A stream that broke opens
// again after the pause, and at once and from the start after a move or when the window switches profile, and the runs it lists again
// replace those kept, told only when they differ. The follower ends when ctx ends, when the client closes, or on a final code
// (FinalCodes).
func (c *Client) FollowPeerRuns(ctx context.Context, req *peersv1.WatchRunsRequest, each func(ListChange[peersv1.StartedRun]),
	opts FollowOptions) *Listing[peersv1.StartedRun] {
	req = orNew(req)
	r := newRoster(peerRunID, true)
	return &Listing[peersv1.StartedRun]{r: r, Follower: Follow(ctx, Course[peersv1.WatchRunsRequest, peersv1.WatchRunsResponse]{
		Open: Opens[peersv1.WatchRunsRequest, peersv1.WatchRunsResponse](peersv1connect.NewPeersServiceClient(c.conn).Watch),
		Request: func(Opening) *peersv1.WatchRunsRequest {
			r.begin()
			return req
		},
		Take: func(msg *peersv1.WatchRunsResponse) bool {
			switch event := msg.GetEvent().(type) {
			case *peersv1.WatchRunsResponse_Run:
				change, ok := r.item(event.Run)
				return passChange(each, change, ok)
			case *peersv1.WatchRunsResponse_Forgotten:
				change, ok := r.removed(peerRunID(event.Forgotten), event.Forgotten)
				return passChange(each, change, ok)
			case *peersv1.WatchRunsResponse_Listed:
				change, ok := r.listed()
				return passChange(each, change, ok)
			}
			return false
		},
	}, c.tracking(req.GetProfile(), opts))}
}

// FollowTrajectoryJobs follows the trajectory compression jobs of req's profile, the window's when req names none
// (TrajectoriesService.Watch). It keeps them newest first, by job ID. It hands each ListReplaced with every job once the stream listed
// them, then ListChanged for each job that starts, makes progress, ends or no longer runs in the server's process, and ListRemoved with
// the job as it was last for each job that is removed. A stream that broke opens again after the pause, and at once and from the start
// after a move or when the window switches profile, and the jobs it lists again replace those kept, told only when they differ. The
// follower ends when ctx ends, when the client closes, or on a final code (FinalCodes).
func (c *Client) FollowTrajectoryJobs(ctx context.Context, req *trajectoriesv1.JobsRequest, each func(ListChange[trajectoriesv1.Job]),
	opts FollowOptions) *Listing[trajectoriesv1.Job] {
	req = orNew(req)
	r := newRoster((*trajectoriesv1.Job).GetId, true)
	trajectories := trajectoriesv1connect.NewTrajectoriesServiceClient(c.conn)
	return &Listing[trajectoriesv1.Job]{r: r, Follower: Follow(ctx, Course[trajectoriesv1.JobsRequest, trajectoriesv1.WatchJobsResponse]{
		Open: Opens[trajectoriesv1.JobsRequest, trajectoriesv1.WatchJobsResponse](trajectories.Watch),
		Request: func(Opening) *trajectoriesv1.JobsRequest {
			r.begin()
			return req
		},
		Take: func(msg *trajectoriesv1.WatchJobsResponse) bool {
			switch event := msg.GetEvent().(type) {
			case *trajectoriesv1.WatchJobsResponse_Job:
				change, ok := r.item(event.Job)
				return passChange(each, change, ok)
			case *trajectoriesv1.WatchJobsResponse_Removed:
				change, ok := r.removed(event.Removed, nil)
				return passChange(each, change, ok)
			case *trajectoriesv1.WatchJobsResponse_Listed:
				change, ok := r.listed()
				return passChange(each, change, ok)
			}
			return false
		},
	}, c.tracking(req.GetProfile(), opts))}
}

// Migrations is a follower of the import record of a profile (FollowMigrations): it keeps the imports by ID, and the source folders a
// cleanup renamed, each the way Listing keeps its list.
type Migrations struct {
	*Follower
	imports *roster[migratev1.Imported]
	cleaned *roster[migratev1.Aside]
}

// Imports returns the imports the follower keeps, in the order of the record. It may be called from any goroutine, the program's
// callbacks included.
func (m *Migrations) Imports() []*migratev1.Imported {
	return m.imports.list()
}

// Cleaned returns the source folders a cleanup renamed that the follower keeps, in the order of the record.
func (m *Migrations) Cleaned() []*migratev1.Aside {
	return m.cleaned.list()
}

// Listed reports whether the whole record arrived, so Imports and Cleaned hold what the record holds.
func (m *Migrations) Listed() bool {
	return m.imports.complete()
}

// asideID returns the ID a follower of migrations keeps aside under: the source, the folder it renamed, the name it renamed it to and
// when, joined by NUL characters.
func asideID(aside *migratev1.Aside) string {
	return aside.GetSource() + "\x00" + aside.GetFrom() + "\x00" + aside.GetTo() + "\x00" + aside.GetAt().AsTime().Format(time.RFC3339Nano)
}

// FollowMigrations follows the import record of req's profile, the window's when req names none (MigrateService.Watch): the imports from
// other agent apps, kept by import ID in the record's order, and the source folders a cleanup renamed, whose ID is the source, the folder,
// its new name and when, joined by NUL characters. Once the stream listed the record it hands imports ListReplaced with every import and
// cleaned ListReplaced with every renamed folder, then imports ListChanged for each import that starts, makes progress, ends or is undone
// and ListRemoved for each import that leaves the record, and cleaned ListChanged for each folder a cleanup renames. Either callback may
// be nil. A stream that broke opens again after the pause, and at once and from the start after a move or when the window switches
// profile, and the record it lists again replaces what was kept, told only where it differs. The follower ends when ctx ends, when the
// client closes, or on a final code (FinalCodes).
func (c *Client) FollowMigrations(ctx context.Context, req *migratev1.WatchRequest, imports func(ListChange[migratev1.Imported]),
	cleaned func(ListChange[migratev1.Aside]), opts FollowOptions) *Migrations {
	req = orNew(req)
	m := &Migrations{imports: newRoster((*migratev1.Imported).GetId, false), cleaned: newRoster(asideID, false)}
	m.Follower = Follow(ctx, Course[migratev1.WatchRequest, migratev1.WatchResponse]{
		Open: Opens[migratev1.WatchRequest, migratev1.WatchResponse](migratev1connect.NewMigrateServiceClient(c.conn).Watch),
		Request: func(Opening) *migratev1.WatchRequest {
			m.imports.begin()
			m.cleaned.begin()
			return req
		},
		Take: func(msg *migratev1.WatchResponse) bool {
			switch event := msg.GetEvent().(type) {
			case *migratev1.WatchResponse_Imported:
				change, ok := m.imports.item(event.Imported)
				return passChange(imports, change, ok)
			case *migratev1.WatchResponse_Removed:
				change, ok := m.imports.removed(event.Removed, nil)
				return passChange(imports, change, ok)
			case *migratev1.WatchResponse_Cleaned:
				change, ok := m.cleaned.item(event.Cleaned)
				return passChange(cleaned, change, ok)
			case *migratev1.WatchResponse_Listed:
				imported, ok := m.imports.listed()
				fresh := passChange(imports, imported, ok)
				aside, ok := m.cleaned.listed()
				return passChange(cleaned, aside, ok) || fresh
			}
			return false
		},
	}, c.tracking(req.GetProfile(), opts))
	return m
}

// BoardEvents is a follower of the events of a kanban board (FollowBoardEvents). It keeps the cursor the follow resumes from and the
// board history the cursor counts in.
type BoardEvents struct {
	*Follower
	mu      sync.Mutex
	cursor  int64
	history string
}

// Cursor returns the cursor that resumes the follow after the last batch of events handed over whole, zero before the stream sent one. A
// program that keeps it can start a later follow where this one stopped, with WatchEventsRequest.after set to it, history set to History
// and resume set. It may be called from any goroutine, the program's callbacks included, and there it is the cursor before the batch the
// event came in.
func (b *BoardEvents) Cursor() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cursor
}

// History returns the board history Cursor counts in, as the last message gave it, empty before the stream sent one. A cursor means
// nothing in another history: the board was deleted and made again, or replaced by an import. It may be called from any goroutine.
func (b *BoardEvents) History() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.history
}

// FollowBoardEvents follows the events of the kanban board req names, the active board when it names none, of req's profile, the
// window's when req names none (KanbanService.WatchEvents). It hands each every event once, in ID order, from where req starts: the
// events after req's cursor, or with a 0 cursor the most recent events when req asks for them and otherwise none, then each event as it
// is written. Every message carries the cursor to resume from and the board's history. A stream that broke opens again after the pause
// from the last cursor taken, with its history and resume set, so no event is missed and none is handed twice. When the events after the
// cursor can no longer all be read (the board pruned some, the cursor lies past the newest event, or it counts in another history
// because the board was deleted and made again or replaced by an import), the server says missed with the board's newest cursor, and the
// follower calls missed, which a nil missed drops. The program then reads the board again (KanbanService.Tasks, Task) before it applies
// the events that follow, which each hands from that cursor on. A message of a history other than the one the follower holds counts as
// missed too, so the program is never handed a gap without being told. After a move or when the window switches profile no cursor
// holds, and the stream opens at once with req as the program gave it, starting over. A request with an unknown event kind ends the
// follower with InvalidArgument, a board that does not exist with NotFound, and it also ends when ctx ends, when the client closes, or on
// another final code (FinalCodes).
func (c *Client) FollowBoardEvents(ctx context.Context, req *kanbanv1.WatchEventsRequest, each func(*kanbanv1.Event), missed func(),
	opts FollowOptions) *BoardEvents {
	req = orNew(req)
	b := &BoardEvents{}
	// seen is the ID of the last event handed over, and held says a message carried a cursor since the follow last started over.
	var seen int64
	held := false
	b.Follower = Follow(ctx, Course[kanbanv1.WatchEventsRequest, kanbanv1.EventsResponse]{
		Open: Opens[kanbanv1.WatchEventsRequest, kanbanv1.EventsResponse](kanbanv1connect.NewKanbanServiceClient(c.conn).WatchEvents),
		Request: func(opening Opening) *kanbanv1.WatchEventsRequest {
			switch {
			case opening == OpeningMoved:
				seen, held = 0, false
				b.mu.Lock()
				b.cursor, b.history = 0, ""
				b.mu.Unlock()
			case opening == OpeningAgain && held:
				again := proto.CloneOf(req)
				again.After, again.History, again.Resume = b.Cursor(), b.History(), true
				return again
			}
			return req
		},
		Take: func(msg *kanbanv1.EventsResponse) bool {
			b.mu.Lock()
			gap := msg.GetMissed() || held && b.history != "" && msg.GetHistory() != "" && msg.GetHistory() != b.history
			if gap {
				// The cursor counts from the board as it stands now, and the IDs of another history may run lower than those seen.
				seen = msg.GetCursor()
				for _, event := range msg.GetEvents() {
					seen = min(seen, event.GetId()-1)
				}
				b.cursor = seen
			}
			if msg.GetHistory() != "" {
				b.history = msg.GetHistory()
			}
			b.mu.Unlock()
			held = true
			if gap && missed != nil {
				missed()
			}
			fresh := gap
			for _, event := range msg.GetEvents() {
				if event.GetId() <= seen {
					continue
				}
				seen, fresh = event.GetId(), true
				if each != nil {
					each(event)
				}
			}
			b.mu.Lock()
			b.cursor = max(b.cursor, msg.GetCursor())
			b.mu.Unlock()
			return fresh
		},
	}, finals(c.tracking(req.GetProfile(), opts), connect.CodeInvalidArgument))
	return b
}
