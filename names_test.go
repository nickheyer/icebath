package icebath

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/remote"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/surface"
)

// TestTheNamesEqualTheServers verifies that every header name, request kind, client kind, device mode, observed state, action and reason
// a program reads here is the one the server and the client mechanics use, so a program that copies them into another language speaks
// the server's words.
func TestTheNamesEqualTheServers(t *testing.T) {
	for _, pair := range [][2]string{
		{HeaderProfile, server.ProfileHeader},
		{HeaderWindow, server.WindowHeader},
		{HeaderLanguage, server.LanguageHeader},
		{HeaderYolo, server.YoloHeader},
		{HeaderTicket, server.TicketHeader},
		{RequestApproval, server.RequestApproval},
		{RequestBrowserCode, server.RequestBrowserCode},
		{RequestClarify, server.RequestClarify},
		{RequestDoctor, server.RequestDoctor},
		{RequestSecret, server.RequestSecret},
		{RequestStatus, server.RequestStatus},
		{RequestSudo, server.RequestSudo},
		{DeviceOff, client.DeviceOff},
		{DeviceAsk, client.DeviceAsk},
		{DeviceAlways, client.DeviceAlways},
		{DeviceBridge, server.DeviceBridge},
		{StateAbsent, client.StateAbsent},
		{StateStarting, server.StateStarting},
		{StateReady, server.StateReady},
		{StateDraining, server.StateDraining},
		{StateHosted, client.StateHosted},
		{AreaSystem, string(doctor.AreaSystem)},
		{BasisSystem, server.BasisSystem},
		{BasisWindow, server.BasisWindow},
	} {
		if pair[0] != pair[1] {
			t.Errorf("the package says %q where the server says %q", pair[0], pair[1])
		}
	}
	if PresenceSessionsMost != server.PresenceSessionsMost {
		t.Errorf("PresenceSessionsMost = %d, want the server's %d", PresenceSessionsMost, server.PresenceSessionsMost)
	}
	if ConnectWait != remote.ReachWait {
		t.Errorf("ConnectWait = %s, want the %s a server gives a saved server it checks", ConnectWait, remote.ReachWait)
	}
	if got, want := Requests(), server.CoreRequestKinds(); !slices.Equal(got, want) {
		t.Errorf("Requests() = %v, want the server's core kinds %v", got, want)
	}
	if got, want := Kinds(), surface.Kinds(); !slices.Equal(got, want) {
		t.Errorf("Kinds() = %v, want the client kinds the server takes %v", got, want)
	}
	var areas []string
	for _, area := range doctor.Areas() {
		areas = append(areas, string(area.ID))
	}
	if want := []string{AreaInstall, AreaSystem, AreaSettings, AreaStorage, AreaModels, AreaNetwork, AreaTools, AreaPrograms, AreaVoice,
		AreaChats, AreaAutomation, AreaExtensions, AreaSafety, AreaProfiles}; !slices.Equal(areas, want) {
		t.Errorf("the doctor's areas are %v, want the package's %v", areas, want)
	}
}

// TestEveryEventOfAServerReachesTheProgram verifies that every kind of event the kernel posts arrives as one of the package's server
// event kinds with all it carries, and that no client event kind can be taken for a server's.
func TestEveryEventOfAServerReachesTheProgram(t *testing.T) {
	serverKinds := []EventKind{EventNotice, EventPublished, EventUnshared, EventClaimed, EventYielded, EventHosting, EventUpdate,
		EventShed, EventStopped}
	for _, kind := range []string{kernel.EventNotice, kernel.EventPublished, kernel.EventUnshared, kernel.EventClaimed, kernel.EventYielded,
		kernel.EventHosting, kernel.EventUpdate, kernel.EventShed, kernel.EventStopped} {
		posted := kernel.Event{Kind: kind, Profile: "work", Text: "Said.", Address: "127.0.0.1:1", PID: 7, Version: "v1.2.3",
			Restart: true, All: true, Err: ErrRestart, Dropped: 2}
		got := served(posted)
		if !slices.Contains(serverKinds, got.Kind) {
			t.Errorf("the kernel's %q arrives as %q, which no server event kind of the package is", kind, got.Kind)
		}
		if got.Profile != posted.Profile || got.Text != posted.Text || got.Address != posted.Address || got.PID != posted.PID ||
			got.Version != posted.Version || !got.Restart || !got.All || got.Err != posted.Err || got.Dropped != posted.Dropped {
			t.Errorf("served(%+v) = %+v, which loses what the event carries", posted, got)
		}
	}
	for _, kind := range []EventKind{EventJoined, EventFell, EventAnswers, EventHostLeft, EventRestarting, EventRefused, EventProfile} {
		if slices.Contains(serverKinds, kind) {
			t.Errorf("the client event kind %q is also a server event kind", kind)
		}
	}
}
