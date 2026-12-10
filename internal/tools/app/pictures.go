package app

import "path/filepath"

// PictureOf creates a Picture from raw image bytes positioned before row at, recording file if it is an absolute path.
func PictureOf(data []byte, file string, at int) *Picture {
	if len(data) == 0 {
		return nil
	}
	return located(&Picture{Data: data, At: at}, file)
}

// EncodedPicture creates a Picture from base64-encoded image data positioned before row at, or nil if text is empty.
func EncodedPicture(text, file string, at int) *Picture {
	if text == "" {
		return nil
	}
	return located(&Picture{Encoded: text, At: at}, file)
}

// Pictures filters out nil entries from pictures while preserving order.
func Pictures(pictures ...*Picture) []*Picture {
	var out []*Picture
	for _, picture := range pictures {
		if picture != nil {
			out = append(out, picture)
		}
	}
	return out
}

// located sets picture.Path when file is an absolute path.
func located(picture *Picture, file string) *Picture {
	if filepath.IsAbs(file) {
		picture.Path = file
	}
	return picture
}
