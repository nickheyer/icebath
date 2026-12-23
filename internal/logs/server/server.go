package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	logs   *logs.Logs
	verbs  *Verbs
}

// Register registers the LogsService RPC handler and returns the shared /logs command handler.
func Register(host *server.Server, cfg *config.Config, lg *logs.Logs) *Verbs {
	verbs := &Verbs{config: cfg, logs: lg}
	host.Register(&service{config: cfg, logs: lg, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	logsv1connect.RegisterLogsServiceHandler(services, s)
}

// Shared reports whether the caller reaches the shared logs outside the profile folder, which hold the records of every profile:
// every caller but a connection held to one profile (server.Scoped), which reads the logs inside its profile's folder alone.
func Shared(ctx context.Context) bool {
	_, scoped := server.Scoped(ctx)
	return !scoped
}

func (s *service) Files(ctx context.Context, request *logsv1.FilesRequest) (*logsv1.FilesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	shared := Shared(ctx)
	response := &logsv1.FilesResponse{}
	for _, file := range s.logs.Catalog(cfg) {
		if !shared {
			var inside bool
			if file, inside = logs.Inside(cfg, file); !inside {
				continue
			}
		}
		response.Files = append(response.Files, fileOf(file))
	}
	return response, nil
}

func (s *service) Read(ctx context.Context, request *logsv1.ReadRequest) (*logsv1.ReadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	asked := Asked{File: request.GetFile(), Count: int(request.GetCount()), Older: request.GetOlder(), Level: request.GetFilter().GetLevel(),
		Component: request.GetFilter().GetComponent(), Session: request.GetFilter().GetSession(), Since: request.GetFilter().GetSince(),
		Search: request.GetFilter().GetSearch()}
	if line := request.GetLine(); line != "" {
		if asked, err = Ask(line); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	read, err := s.verbs.read(ctx, cfg, asked, Shared(ctx), defaultLines)
	if err != nil {
		return nil, err
	}
	response := &logsv1.ReadResponse{File: fileOf(read.file), Filter: filterOf(read.asked), Cut: read.Cut, Count: int32(read.asked.Count),
		Older: read.asked.Older, Components: read.Components, Sessions: read.Sessions, Levels: read.Levels}
	for _, record := range read.Records {
		response.Records = append(response.Records, recordOf(record))
	}
	response.Offsets, response.Marks = pointsOf(read.Ends)
	return response, nil
}

func (s *service) Follow(ctx context.Context, request *logsv1.FollowRequest, stream logsv1connect.LogsServiceFollowServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	name := cmp.Or(request.GetFile(), mainLog)
	file, found := s.logs.Find(cfg, name)
	if !found {
		return connect.NewError(connect.CodeNotFound, "Log "+name+" not found. Run /logs list to see logs for profile "+cfg.Profile()+".")
	}
	if !Shared(ctx) {
		if file, found = logs.Inside(cfg, file); !found {
			return connect.NewError(connect.CodePermissionDenied, file.Title+" is outside the profile folder and holds the records of "+
				"every profile, so only an icebath client connected for every profile can follow it.")
		}
	}
	asked := Asked{Level: request.GetFilter().GetLevel(), Component: request.GetFilter().GetComponent(),
		Session: request.GetFilter().GetSession(), Since: request.GetFilter().GetSince(), Search: request.GetFilter().GetSearch()}
	filter, err := asked.filter()
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	points, err := pointsFrom(file, request.GetOffsets(), request.GetMarks())
	if err != nil {
		return err
	}
	keep := cfg.GetInt(logsconfig.Backups)
	return logs.Follow(ctx, file.Paths, keep, points, filter, func(records []logs.Record, after []logs.Point) error {
		response := &logsv1.FollowResponse{}
		response.Offsets, response.Marks = pointsOf(after)
		for _, record := range records {
			response.Records = append(response.Records, recordOf(record))
		}
		return stream.Send(response)
	})
}

// pointsFrom returns the points a follow of file goes on from, one for each of its paths, from the offsets and marks a client sent back
// as a response gave them, or none when it sent no offsets.
func pointsFrom(file logs.Log, offsets []int64, marks []string) ([]logs.Point, error) {
	switch {
	case len(offsets) == 0 && len(marks) == 0:
		return nil, nil
	case len(offsets) != len(file.Paths):
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The follow names %s, but %s has %s. Read the log again "+
			"and follow it from the offsets the read returns.", strs.Count(len(offsets), "offset"), file.Title, strs.Count(len(file.Paths), "file")))
	case len(marks) > 0 && len(marks) != len(offsets):
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The follow names %s and %s. Send the offsets and the "+
			"marks of the same response.", strs.Count(len(offsets), "offset"), strs.Count(len(marks), "mark")))
	}
	points := make([]logs.Point, len(offsets))
	for i, offset := range offsets {
		points[i].Offset = offset
		if i < len(marks) {
			points[i].Mark = marks[i]
		}
		if !points[i].Valid() {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Offset %d of the follow, with its mark, is not one this "+
				"server gave. Read the log again and follow it from the offsets the read returns.", i+1))
		}
	}
	return points, nil
}

// pointsOf returns the offsets and the marks of points, in their order.
func pointsOf(points []logs.Point) (offsets []int64, marks []string) {
	for _, point := range points {
		offsets, marks = append(offsets, point.Offset), append(marks, point.Mark)
	}
	return offsets, marks
}

// fileOf converts a logs.Log to its protobuf representation.
func fileOf(file logs.Log) *logsv1.File {
	out := &logsv1.File{Name: file.Name, Title: file.Title, Paths: slices.Clone(file.Paths), Own: file.Own, Size: file.Size,
		Older: int32(file.Older)}
	if !file.Written.IsZero() {
		out.Written = timestamppb.New(file.Written)
	}
	return out
}

// filterOf converts an Asked filter to its protobuf representation.
func filterOf(asked Asked) *logsv1.Filter {
	return &logsv1.Filter{Level: asked.Level, Component: asked.Component, Session: asked.Session, Since: asked.Since, Search: asked.Search}
}

// recordOf converts a logs.Record to its protobuf representation.
func recordOf(record logs.Record) *logsv1.Record {
	out := &logsv1.Record{Level: record.Level, Message: record.Message, Caller: record.Caller, Component: record.Component,
		Session: record.Session, Profile: record.Profile, Text: record.Text, Line: record.Line()}
	if !record.Time.IsZero() {
		out.Time = timestamppb.New(record.Time)
	}
	for _, field := range record.Fields {
		out.Fields = append(out.Fields, &logsv1.Field{Name: field.Name, Value: field.Value})
	}
	return out
}
