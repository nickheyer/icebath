package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/images"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Notices for a chat message saved before a restart that is not answered after it.
const (
	senderRevoked   = "A message saved before the restart was not answered because its sender no longer has access."
	inputsChanged   = "A message saved before the restart was not answered because its attachments changed or are gone. Send it again."
	nativeInputsKey = "native_text_v1"
)

// errRetainedChanged reports a retained attachment whose bytes no longer match the reference its message was saved with.
var errRetainedChanged = errors.New("the retained attachment no longer matches its saved size and digest")

// chatInput is what the admission of a chat message keeps beside its text: the retained copies of its attachments, which hold their
// bytes for as long as the message waits, and where the message came from.
type chatInput struct {
	retained []gateway.Retained
	// images names the retained copies the live message gave the model as images; the others reached it by path only.
	images []string
	source chatSource
}

// chatSource is where a chat message was written and by whom, recorded as native_text_v1.source.
type chatSource struct {
	Platform string `json:"platform"`
	// Intake is the profile whose chat app took the message in and whose access settings admitted its sender, which is not the
	// session's profile for a chat a profile route hands over.
	Intake string         `json:"intake,omitempty"`
	ChatID string         `json:"chat_id"`
	Chat   gateway.Chat   `json:"chat"`
	From   gateway.Person `json:"from"`
	// Message is the chat app's ID of the message, which the reply to it answers and a retraction names. It is kept so a message
	// that waits across a restart is still that message afterwards.
	Message string `json:"message_id,omitempty"`
	// Injected is set for a message an integration sent into the chat's session, whose turn lets the session's background work
	// finish (forks.go awaitForks).
	Injected bool `json:"injected,omitempty"`
}

// message returns the chat app's ID of the message in was saved for, or empty.
func (in *chatInput) message() string {
	if in == nil {
		return ""
	}
	return in.source.Message
}

// asker returns the chat sender a saved message's turn asks for approvals, zero for a message from no chat.
func (in *chatInput) asker() approvals.Asker {
	if in == nil || in.source.Platform == "" {
		return approvals.Asker{}
	}
	return approvals.Asker{ID: in.source.From.ID, Name: in.source.From.Name, Chat: cmp.Or(in.source.Chat.Kind, gateway.Direct)}
}

// injected reports whether the saved message was sent by an integration.
func (in *chatInput) injected() bool {
	return in != nil && in.source.Injected
}

// chatInputOf returns what the admission of said keeps, or nil for a message with neither retained attachments nor a chat app.
func chatInputOf(said gateway.Said) *chatInput {
	if len(said.Media) == 0 && said.Platform == "" {
		return nil
	}
	in := &chatInput{retained: said.Media, source: chatSource{Platform: said.Platform, Intake: said.Intake, ChatID: said.Chat.ID,
		Chat: said.Chat, From: said.From, Message: said.ID, Injected: said.Waits}}
	for _, file := range said.Files {
		if file.Kind == gateway.Image || file.Kind == gateway.Sticker {
			in.images = append(in.images, file.Path)
		}
	}
	return in
}

// native returns the native_text_v1 block of an admission payload for in, or nil when there is nothing to keep. The session store reads
// its media list to hold the retained copies while the message waits.
func (in *chatInput) native() map[string]any {
	if in == nil {
		return nil
	}
	block := map[string]any{}
	if len(in.retained) > 0 {
		refs := make([]any, len(in.retained))
		for i, kept := range in.retained {
			refs[i] = kept.Object()
		}
		block["media"] = refs
		if len(in.images) > 0 {
			block["images"] = in.images
		}
	}
	if in.source.Platform != "" {
		block["source"] = in.source
	}
	if len(block) == 0 {
		return nil
	}
	return block
}

// chatInputIn reads back what a stored admission kept of a chat message, or nil.
func chatInputIn(payload *jsonx.Object) *chatInput {
	native, ok := payload.Value(nativeInputsKey).(*jsonx.Object)
	if !ok {
		return nil
	}
	in := &chatInput{}
	if refs, ok := native.Value("media").([]any); ok {
		for _, ref := range refs {
			object, ok := ref.(*jsonx.Object)
			if !ok {
				continue
			}
			path, _ := object.Value("path").(string)
			digest, _ := object.Value("sha256").(string)
			if path != "" && digest != "" {
				in.retained = append(in.retained, gateway.Retained{Path: path, SHA256: digest, Size: cast.ToInt64(object.Value("size"))})
			}
		}
	}
	if paths, ok := native.Value("images").([]any); ok {
		for _, path := range paths {
			if path, ok := path.(string); ok && path != "" {
				in.images = append(in.images, path)
			}
		}
	}
	if source, ok := native.Value("source").(*jsonx.Object); ok {
		if data, err := source.MarshalJSON(); err == nil && json.Unmarshal(data, &in.source) != nil {
			in.source = chatSource{}
		}
	}
	if len(in.retained) == 0 && in.source.Platform == "" {
		return nil
	}
	return in
}

// restoredInput checks a chat message saved before a restart before it runs: its sender must still have access in its chat, and every
// retained attachment must still be the bytes it was saved with, never other bytes under the same name. It returns the images the live
// message carried to the model, rebuilt from the retained copies, or the notice that refuses the message.
func (a *Agent) restoredInput(ctx context.Context, r *run, in *chatInput) ([]*sessionsv1.Media, string) {
	if in == nil {
		return nil, ""
	}
	if in.source.Platform != "" && a.chats != nil {
		// The sender is checked against the profile that admitted the message, as that profile's settings stand today.
		intake := cmp.Or(in.source.Intake, r.profileName())
		if host := a.chats.Host(); host != nil && !host.Readmits(ctx, intake, in.source.Platform, in.source.Chat, in.source.From) {
			return nil, senderRevoked
		}
	}
	var media []*sessionsv1.Media
	for _, kept := range in.retained {
		image, err := restoredFile(kept, slices.Contains(in.images, kept.Path))
		if err != nil {
			log.Warn().Str("session", r.sessionID()).Str("path", kept.Path).Err(err).Msg("Saved chat message refused: an attachment changed")
			return nil, inputsChanged
		}
		if image != nil {
			media = append(media, image)
		}
	}
	return media, ""
}

// restoredFile verifies a retained copy against its reference and, for a copy the live message gave the model as an image, returns it
// as model media again (within the chat image limit and in a format the model takes, as the live message did), or nil for any other file.
func restoredFile(kept gateway.Retained, image bool) (*sessionsv1.Media, error) {
	info, err := os.Stat(kept.Path)
	if err != nil {
		return nil, err
	}
	if info.Size() != kept.Size {
		return nil, errRetainedChanged
	}
	if !image || info.Size() > chatImageLimit {
		f, err := os.Open(kept.Path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, f); err != nil {
			return nil, err
		}
		if hex.EncodeToString(sum.Sum(nil)) != kept.SHA256 {
			return nil, errRetainedChanged
		}
		return nil, nil
	}
	data, err := os.ReadFile(kept.Path)
	if err != nil {
		return nil, err
	}
	if digest := sha256.Sum256(data); hex.EncodeToString(digest[:]) != kept.SHA256 {
		return nil, errRetainedChanged
	}
	kind := images.Sniff(data)
	if kind == "" {
		return nil, nil
	}
	fitted, converted, err := fitImage(data, kind, images.Universal)
	if err != nil {
		return nil, nil
	}
	return &sessionsv1.Media{MimeType: fitted, Data: converted}, nil
}

// retaken reports whether session r already holds an input principal sent under request: a message delivered again, such as a chat
// message whose first delivery the session took before a restart lost its acknowledgement. An unreadable ledger reports false, and the
// message's own admission then decides.
func (a *Agent) retaken(ctx context.Context, r *run, principal authority.Principal, request string) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	row, err := store.Ledger().Find(ctx, principal, r.sessionID(), authority.RequestID(request))
	return err == nil && row != nil
}

// failedWith returns the provider reason a reply failed with and when the provider said the failing limit lifts, both zero for a
// reply that stopped, succeeded, or failed without a classified provider error.
func failedWith(err error, stopped bool) (provider.Reason, time.Time) {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || stopped {
		return "", time.Time{}
	}
	var until time.Time
	if reset := resetOf(failure); reset > 0 {
		until = time.Now().Add(reset)
	}
	return agentfailure.ReasonOf(failure), until
}

// resumes reports whether this boot resumes interrupted replies: the gateway's restart loop guard skips them at a boot that continues
// a loop of restarts (gateway Resuming). Without a gateway every boot resumes.
func (a *Agent) resumes() bool {
	if a.chats == nil {
		return true
	}
	if host := a.chats.Host(); host != nil {
		return host.Resuming()
	}
	return true
}
