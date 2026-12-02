package server

import (
	"fmt"
	"net/http"

	"connectrpc.com/connect/v2"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Types of image the model reads as they are, by the type their bytes say
var readImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// Refusal of the images a window's message hands the model, nil when each is an image the model reads, as its bytes say whatever type it
// was sent as, and no larger than an image of a chat's message may be; the type each is sent as is the one its bytes say
func checkedImages(media []*sessionsv1.Media) error {
	for i, image := range media {
		data := image.GetData()
		said := http.DetectContentType(data)
		switch {
		case len(data) == 0:
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The %s image of the message is empty. Attach it again.",
				strs.Ordinal(i+1)))
		case !readImages[said]:
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The %s image of the message is no PNG, JPEG, GIF or WebP "+
				"image, the kinds the model reads. Send it in one of those.", strs.Ordinal(i+1)))
		case len(data) > chatImageLimit:
			return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The %s image of the message is %s, more than the %s an image "+
				"may be. Send a smaller one.", strs.Ordinal(i+1), strs.Size(float64(len(data))), strs.Size(chatImageLimit)))
		}
		image.MimeType = said
	}
	return nil
}
