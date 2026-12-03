package app

import "path/filepath"

// Picture of the bytes of an image a result holds, drawn before the row at of the result's rows, the file of it at full size named when
// that is a whole path; nil for no bytes. The window draws it through the kit's picture element, as its terminal and Images draw pictures
func PictureOf(data []byte, file string, at int) *Picture {
	if len(data) == 0 {
		return nil
	}
	return located(&Picture{Data: data, At: at}, file)
}

// Picture of an image a result holds as base64 text, such as the content of an MCP tool, drawn as PictureOf draws one: the text is decoded
// off the UI loop as the picture is laid out
func EncodedPicture(text, file string, at int) *Picture {
	if text == "" {
		return nil
	}
	return located(&Picture{Encoded: text, At: at}, file)
}

// The pictures given that are some, in order, for a result's Pictures
func Pictures(pictures ...*Picture) []*Picture {
	var out []*Picture
	for _, picture := range pictures {
		if picture != nil {
			out = append(out, picture)
		}
	}
	return out
}

// The picture with the file of it at full size when that is a whole path
func located(picture *Picture, file string) *Picture {
	if filepath.IsAbs(file) {
		picture.Path = file
	}
	return picture
}
