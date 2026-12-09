package app

import "path/filepath"

// PictureOf returns a picture made from image bytes in a result, drawn before row at in the result rows. It records file as the path to the
// full-size image when file is an absolute path, and returns nil when data is empty. The window draws the picture with the kit picture
// element, in the image format that its terminal supports and the Images setting selects
func PictureOf(data []byte, file string, at int) *Picture {
	if len(data) == 0 {
		return nil
	}
	return located(&Picture{Data: data, At: at}, file)
}

// EncodedPicture returns a picture made from base64 image text in a result, for example MCP tool content, or nil when text is empty. The
// window draws it like a picture from PictureOf and decodes the text off the UI loop while it lays out the picture
func EncodedPicture(text, file string, at int) *Picture {
	if text == "" {
		return nil
	}
	return located(&Picture{Encoded: text, At: at}, file)
}

// Pictures returns the given pictures that are not nil, in order, for Shown.Pictures
func Pictures(pictures ...*Picture) []*Picture {
	var out []*Picture
	for _, picture := range pictures {
		if picture != nil {
			out = append(out, picture)
		}
	}
	return out
}

// located sets the picture path to file when file is an absolute path, and returns the picture
func located(picture *Picture, file string) *Picture {
	if filepath.IsAbs(file) {
		picture.Path = file
	}
	return picture
}
