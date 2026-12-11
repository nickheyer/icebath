package server

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
)

// stamp converts t to a protobuf Timestamp, returning nil for zero values.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// toLimits converts Limits and store constants into a CapabilitiesResponse proto.
func toLimits(limits Limits) *roomsv1.CapabilitiesResponse {
	return &roomsv1.CapabilitiesResponse{Authority: limits.Authority, LeastMembers: int32(limits.LeastMembers),
		MostMembers: int32(limits.MostMembers), MaxRounds: int32(limits.Rounds), MaxMessages: int32(limits.Messages),
		MaxContinues: room.MaxContinues, PageLimit: room.PageLimit, FileBytes: room.MaxFileBytes, MessageFiles: room.MaxMessageFiles,
		MessageBytes: room.MaxMessageBytes, Profiles: limits.Profiles, NameChars: room.MaxName,
		Routing: []string{room.RoutingEveryone, room.RoutingLead, room.RoutingAuto}, Driver: limits.Driver, Peers: limits.Peers,
		Link: toLink(limits.Link)}
}

// toLink converts the caller profile's seating catalog into the proto answer.
func toLink(catalog link.Catalog) *roomsv1.RoomLink {
	return &roomsv1.RoomLink{Enabled: catalog.URL != "", Profile: catalog.Policy.Profile, Url: catalog.URL, Security: catalog.Security,
		Reason: catalog.Reason, Advice: advice(catalog)}
}

// advice names what to change so rooms on other icebaths can seat the catalog's profile, or returns "" when they already can.
func advice(catalog link.Catalog) string {
	switch {
	case catalog.URL != "":
		return ""
	case catalog.Reason == link.NoApprovals:
		return "Profile " + catalog.Policy.Profile + " runs commands without approval, so rooms on other icebaths cannot seat it. " +
			"Turn approvals back on in /settings approvals."
	case catalog.Reason == link.BadAddress:
		return "The public address of this icebath cannot be used by other icebaths. It must use https, or http on loopback. " +
			"Change Public address in /settings server."
	}
	return "Other icebaths cannot add your profiles until Public address is set in /settings server."
}

// toMember converts a room.Member and optional remote link state into a proto Member.
func toMember(member room.Member, links map[string]room.Link) *roomsv1.Member {
	out := &roomsv1.Member{Id: member.ID, Profile: member.Profile, Handle: member.Handle, Name: member.Name}
	if member.Peer != nil {
		out.Peer, out.PeerProfile, out.Installation = member.Peer.Name, member.Peer.Profile, member.Peer.Installation
		if kept, ok := links[member.ID]; ok {
			out.Link, out.LinkError = kept.Status, kept.Error
		}
	}
	return out
}

// fromMembers converts proto members for room creation, mapping peer entries to remote member specs.
func fromMembers(members []*roomsv1.Member) []room.Member {
	out := make([]room.Member, len(members))
	for i, member := range members {
		out[i] = room.Member{ID: member.GetId(), Profile: member.GetProfile(), Handle: member.GetHandle(), Name: member.GetName()}
		if peer := member.GetPeer(); peer != "" {
			out[i].Profile, out[i].Peer = "", &room.Peer{Name: peer, Profile: member.GetPeerProfile()}
		}
	}
	return out
}

// fromRoster converts proto members for roster edits, preserving remote peer fields for matching existing seats.
func fromRoster(members []*roomsv1.Member) []room.Member {
	out := make([]room.Member, len(members))
	for i, member := range members {
		out[i] = room.Member{ID: member.GetId(), Profile: member.GetProfile(), Handle: member.GetHandle(), Name: member.GetName()}
		if member.GetPeer() != "" || member.GetInstallation() != "" {
			out[i].Profile, out[i].Peer = "", &room.Peer{Name: member.GetPeer(), Profile: member.GetPeerProfile(),
				Installation: member.GetInstallation()}
		}
	}
	return out
}

// toShare converts a room.Share to its protobuf representation.
func toShare(share room.Share) *roomsv1.Share {
	return &roomsv1.Share{Peer: share.Peer, Profile: share.Profile, Pushed: share.Pushed, Removing: share.Removing, Error: share.Error,
		Synced: stamp(share.Synced)}
}

// toEvidence converts a room.Evidence record to its protobuf representation.
func toEvidence(evidence room.Evidence) *roomsv1.Evidence {
	out := &roomsv1.Evidence{Authority: evidence.Authority, Epoch: evidence.Epoch, Revision: evidence.Revision, Through: evidence.Through,
		Captured: stamp(evidence.Captured), Partial: evidence.Partial, StopSeq: evidence.Stop.Seq, Stop: evidence.Stop.Cancel,
		Limits: evidence.Limits}
	for _, task := range evidence.Tasks {
		out.Tasks = append(out.Tasks, &roomsv1.EvidenceTask{Task: task.Task, Member: task.Member, Answers: task.Answers, Status: task.Status,
			Generation: task.Generation, Source: task.Source})
	}
	for _, run := range evidence.Runs {
		out.Runs = append(out.Runs, &roomsv1.EvidenceRun{Task: run.Task, Generation: run.Generation, Member: run.Member,
			Installation: run.Installation, Profile: run.Profile, Run: run.Run})
	}
	return out
}

func toFile(file room.File) *roomsv1.File {
	return &roomsv1.File{Id: file.ID, Kind: file.Kind, Name: file.Name, Size: file.Size, Mime: file.Mime}
}

func toFiles(files []room.File) []*roomsv1.File {
	if len(files) == 0 {
		return nil
	}
	out := make([]*roomsv1.File, len(files))
	for i, file := range files {
		out[i] = toFile(file)
	}
	return out
}

// fromFiles converts proto file descriptors to room.File slices.
func fromFiles(files []*roomsv1.File) []room.File {
	if len(files) == 0 {
		return nil
	}
	out := make([]room.File, len(files))
	for i, file := range files {
		out[i] = room.File{ID: file.GetId(), Kind: file.GetKind(), Name: file.GetName(), Size: file.GetSize(), Mime: file.GetMime()}
	}
	return out
}

// toRoom converts a State to a proto Room, optionally including full task, approval, pending, and pause details.
func toRoom(state State, whole bool) *roomsv1.Room {
	found := state.Room
	out := &roomsv1.Room{Id: found.ID, Name: found.Name, Members: make([]*roomsv1.Member, len(found.Members)), Authority: found.Authority,
		Epoch: found.Epoch, Revision: found.Revision, Latest: found.Latest, Created: stamp(found.Created), Updated: stamp(found.Updated),
		Disbanded: stamp(found.Disbanded), Here: state.Here, Status: toStatus(state, whole), Queued: int32(state.Queued)}
	for i, member := range found.Members {
		out.Members[i] = toMember(member, state.Links)
	}
	if state.Replica != nil {
		out.Replica, out.Home, out.Synced = true, state.Replica.Label, stamp(state.Replica.Synced)
	}
	for _, share := range state.Shares {
		out.Shares = append(out.Shares, toShare(share))
	}
	return out
}

// toStatus converts State work metrics (and full details when whole is true) to a proto Status.
func toStatus(state State, whole bool) *roomsv1.Status {
	status := &roomsv1.Status{Running: state.Standing.Held, Working: state.Working(), Blocked: state.Blocked(), Stalled: state.Stall.Stalled,
		Waiting: int32(state.Waiting()), Counts: make(map[string]int32, len(state.Standing.Counts)), Error: state.Stall.Error}
	for standing, n := range state.Standing.Counts {
		status.Counts[standing] = int32(n)
	}
	if !whole {
		return status
	}
	for _, task := range state.Tasks {
		out := toTask(task)
		if now, ok := state.Activity[task.Task]; ok {
			out.Tool, out.Progressed = now.Tool, stamp(now.Progressed)
		}
		status.Tasks = append(status.Tasks, out)
	}
	for _, ask := range state.Asks {
		status.Approvals = append(status.Approvals, toApproval(ask))
	}
	for _, pending := range state.Pending() {
		status.Pending = append(status.Pending, toPending(pending))
	}
	status.Pause = &roomsv1.Pause{Discussion: state.Pause.Discussion, Thread: state.Pause.Thread, Grants: int32(state.Pause.Grants),
		Most: room.MaxContinues, Paused: state.Pause.Paused}
	return status
}

func toTask(task room.Task) *roomsv1.Task {
	out := &roomsv1.Task{Id: task.Task, Room: task.Room, Thread: task.Thread, Turn: task.Turn, Member: task.Work.Member, Status: task.Status,
		Generation: task.Generation, Cancels: task.Cancels, Source: task.Work.Source, Created: stamp(task.Created),
		Updated: stamp(task.Updated), Started: stamp(task.Started), Ended: stamp(task.Finished), Lost: stamp(task.Lost),
		Round: int32(task.Work.Round)}
	if task.Result != nil {
		out.Reason, out.Error, out.Retryable = task.Result.Reason, task.Result.Error, task.Result.Retryable
	}
	return out
}

func toApproval(ask room.Ask) *roomsv1.Approval {
	return &roomsv1.Approval{Member: ask.Member, Task: ask.Task, Generation: ask.Generation, Request: ask.Request, Command: ask.Command,
		Reason: ask.Reason, Title: ask.Title, Choices: ask.Choices, Asked: stamp(ask.Asked), Deadline: stamp(ask.Deadline),
		Choice: ask.Choice}
}

func toPending(pending Pending) *roomsv1.Pending {
	return &roomsv1.Pending{Task: pending.Task, Member: pending.Member, Status: pending.Status, Reason: pending.Reason, Retry: pending.Retry,
		Discard: pending.Discard, Generation: pending.Generation, Cancels: pending.Cancels, Since: stamp(pending.Since)}
}

func toActor(actor room.Actor) *roomsv1.Actor {
	return &roomsv1.Actor{Kind: actor.Kind, Id: actor.ID, Name: actor.Name, Profile: actor.Profile}
}

func toCoordinates(at room.Coordinates) *roomsv1.Coordinates {
	return &roomsv1.Coordinates{Discussion: at.Discussion, Thread: at.Thread, Member: at.Member, Index: int32(at.Index),
		Round: int32(at.Round), Task: at.Task, Turn: at.Turn}
}

// toEvent converts a room.Event and its typed payload into a proto Event.
func toEvent(event room.Event) *roomsv1.Event {
	out := &roomsv1.Event{Room: event.Room, Seq: event.Seq, Id: event.ID, Kind: event.Kind(), Actor: toActor(event.Actor),
		Epoch: event.Epoch, At: stamp(event.At)}
	switch said := event.Payload.(type) {
	case room.Message:
		out.Payload = &roomsv1.Event_Message{Message: &roomsv1.Message{Thread: said.Thread, Text: said.Text, Files: toFiles(said.Files)}}
	case room.Reply:
		out.Payload = &roomsv1.Event_Reply{Reply: &roomsv1.Reply{Coordinates: toCoordinates(said.Coordinates), Text: said.Text,
			Files: toFiles(said.Files), To: said.To}}
	case room.Start:
		out.Payload = &roomsv1.Event_Start{Start: &roomsv1.Start{Coordinates: toCoordinates(said.Coordinates),
			Generation: said.Generation}}
	case room.Settlement:
		out.Payload = &roomsv1.Event_Settlement{Settlement: &roomsv1.Settlement{Coordinates: toCoordinates(said.Coordinates),
			Seen: said.Seen, Reply: said.Reply, Passed: said.Passed}}
	case room.Failure:
		out.Payload = &roomsv1.Event_Failure{Failure: &roomsv1.Failure{Coordinates: toCoordinates(said.Coordinates), Seen: said.Seen,
			Error: said.Error, Reason: said.Reason}}
	case room.Cancellation:
		out.Payload = &roomsv1.Event_Cancellation{Cancellation: &roomsv1.Cancellation{Coordinates: toCoordinates(said.Coordinates),
			Seen: said.Seen, Reason: said.Reason}}
	case room.Deferral:
		out.Payload = &roomsv1.Event_Deferral{Deferral: &roomsv1.Deferral{Coordinates: toCoordinates(said.Coordinates),
			Seen: said.Seen, Generation: said.Generation, Reason: said.Reason}}
	case room.Creation:
		out.Payload = &roomsv1.Event_Creation{Creation: &roomsv1.Creation{Name: said.Name, Members: said.Members}}
	case room.Renaming:
		out.Payload = &roomsv1.Event_Renaming{Renaming: &roomsv1.Renaming{Name: said.Name}}
	case room.Disbanding:
		out.Payload = &roomsv1.Event_Disbanding{Disbanding: &roomsv1.Disbanding{}}
	case room.Halt:
		out.Payload = &roomsv1.Event_Halt{Halt: &roomsv1.Halt{Cancel: said.Cancel}}
	case room.Activity:
		out.Payload = &roomsv1.Event_Activity{Activity: &roomsv1.Activity{Discussion: said.Discussion, Thread: said.Thread,
			Status: said.Status, Reason: said.Reason}}
	case room.Continuation:
		out.Payload = &roomsv1.Event_Continuation{Continuation: &roomsv1.Continuation{Discussion: said.Discussion, Thread: said.Thread,
			Grant: int32(said.Grant)}}
	case room.Outage:
		out.Payload = &roomsv1.Event_Outage{Outage: &roomsv1.Outage{Error: said.Error, Reason: said.Reason}}
	case room.Claim:
		out.Payload = &roomsv1.Event_Claim{Claim: &roomsv1.Claim{Previous: said.Previous, Authority: said.Authority, Epoch: said.Epoch,
			Promoted: said.Promoted, Reason: said.Reason}}
	case room.Loss:
		out.Payload = &roomsv1.Event_Loss{Loss: &roomsv1.Loss{Previous: said.Previous, Authority: said.Authority, Epoch: said.Epoch}}
	case room.Settings:
		out.Payload = &roomsv1.Event_Settings{Settings: toSettings(said)}
	case room.Membership:
		out.Payload = &roomsv1.Event_Membership{Membership: &roomsv1.MembersChanged{Previous: toSeats(said.Previous),
			Members: toSeats(said.Members), Revision: said.Revision}}
	case room.Routed:
		out.Payload = &roomsv1.Event_Routed{Routed: &roomsv1.Routed{Discussion: said.Discussion, Thread: said.Thread,
			Members: said.Members, Everyone: said.Everyone, Fallback: said.Fallback}}
	case room.Assignment:
		out.Payload = &roomsv1.Event_Assignment{Assignment: &roomsv1.Assignment{Discussion: said.Discussion, Thread: said.Thread,
			Task: said.Task, Lead: said.Lead, Members: said.Members, Fallback: said.Fallback}}
	case room.Tools:
		uses := make([]*roomsv1.ToolUse, len(said.Tools))
		for i, use := range said.Tools {
			uses[i] = &roomsv1.ToolUse{Name: use.Name, Failed: use.Failed, Seconds: use.Seconds}
		}
		out.Payload = &roomsv1.Event_Tools{Tools: &roomsv1.Tools{Member: said.Member, Reply: said.Reply, Tools: uses,
			Omitted: int32(said.Omitted)}}
	}
	return out
}

// toSettings converts room.Settings to a proto ContextSet.
func toSettings(settings room.Settings) *roomsv1.ContextSet {
	return &roomsv1.ContextSet{Purpose: settings.Purpose, Notes: settings.Notes, Routing: settings.Routing, Lead: settings.Lead}
}

// toSeats converts a historical member slice to proto Members without live link status.
func toSeats(members []room.Member) []*roomsv1.Member {
	out := make([]*roomsv1.Member, len(members))
	for i, member := range members {
		out[i] = toMember(member, nil)
	}
	return out
}

// toLog converts a room.Page to a proto LogResponse.
func toLog(page room.Page) *roomsv1.LogResponse {
	out := &roomsv1.LogResponse{Events: make([]*roomsv1.Event, len(page.Events)), Cursor: page.Cursor, Latest: page.Latest,
		More: page.More, Authority: page.Authority, Epoch: page.Epoch}
	for i, event := range page.Events {
		out.Events[i] = toEvent(event)
	}
	return out
}

// toDisband converts a Tombstone and stopped reply count to a proto DisbandResponse.
func toDisband(left room.Tombstone, stopped int) *roomsv1.DisbandResponse {
	out := &roomsv1.DisbandResponse{Room: left.Room, Disbanded: stamp(left.Disbanded), Expired: left.Expired, Existed: left.Replayed,
		Stopped: int32(stopped)}
	if left.Event != nil {
		out.Event = toEvent(*left.Event)
	}
	return out
}
