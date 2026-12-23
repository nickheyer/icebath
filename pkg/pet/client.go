package pet

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
)

// FileMost is the largest pet file, a zip or a sprite sheet, that a client sends to PetService.Install and that the server downloads
// or takes.
const FileMost = 32 << 20

// InstallFrom builds the Install request that text names: an http or https URL the server downloads, a file on this computer (a pet
// zip or a sprite sheet, read here and sent whole, at most FileMost bytes), or else the name of an index entry. A leading ~ names the
// home folder, and a relative path is read from folder, or from this process's working folder when folder is empty. A text with a path
// separator that names no readable file is refused, so a mistyped path never installs the index entry of that name.
func InstallFrom(text, folder string) (*petv1.InstallRequest, error) {
	from := strings.TrimSpace(text)
	if from == "" {
		return nil, errors.New("Name a pet from the index, a URL, or a pet file to install.")
	}
	lower := strings.ToLower(from)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		return &petv1.InstallRequest{Address: from}, nil
	}
	path := fsx.ExpandHome(from)
	if !filepath.IsAbs(path) && folder != "" {
		path = filepath.Join(folder, path)
	}
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Size() > FileMost:
		return nil, fmt.Errorf("The file %s is larger than the %d MB pet file limit.", from, FileMost>>20)
	case err == nil && info.Mode().IsRegular():
		data, err := readFile(path)
		if err != nil {
			return nil, err
		}
		return &petv1.InstallRequest{Data: data, File: filepath.Base(path)}, nil
	case err == nil && info.IsDir():
		return nil, fmt.Errorf("%s is a folder. Name a pet zip, a sprite sheet, or a URL.", from)
	case err == nil:
		return nil, fmt.Errorf("%s is not a regular file. Name a pet zip, a sprite sheet, or a URL.", from)
	case strings.ContainsAny(from, `/\`) && !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("The file %s could not be read: %v.", from, err)
	case strings.ContainsAny(from, `/\`):
		return nil, fmt.Errorf("No file was found at %s.", from)
	}
	return &petv1.InstallRequest{Entry: from}, nil
}

// readFile reads a pet file of at most FileMost bytes, refusing a larger one without reading past the limit.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("The file %s could not be read: %v.", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, FileMost+1))
	if err != nil {
		return nil, fmt.Errorf("The file %s could not be read: %v.", path, err)
	}
	if len(data) > FileMost {
		return nil, fmt.Errorf("The file %s is larger than the %d MB pet file limit.", path, FileMost>>20)
	}
	return data, nil
}
