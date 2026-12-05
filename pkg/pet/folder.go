package pet

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Names a sheet has in a pet's folder when pet.json names none that is there, in the order they are looked for
var sheetNames = []string{"spritesheet.webp", "spritesheet.png", "sprite.webp", "sprite.png"}

// Most bytes of one file of a pet taken from a zip, and of the files of a zip in all
const (
	zipFileMost = 32 << 20
	zipMost     = 64 << 20
)

// No pet of the name is in the folder
var ErrNoPet = errors.New("no such pet")

// One pet of a folder
type Pet struct {
	// Name of its folder, which names it everywhere
	Name string
	// What a user calls it, its name when pet.json gives none, and what it is
	Title, About string
	Dir          string
	// File of its sheet
	Sheet    string
	Manifest Manifest
}

// Whether /hatch made the pet
func (p Pet) Hatched() bool { return p.Manifest.CreatedBy() == Generator }

// A pet folder of a folder that holds no usable pet, and why
type Broken struct {
	Name, Dir, Why string
}

// A folder holding pets, each in a folder of its own named by the pet
type Folder string

// Names a pet folder may have: a letter or digit first, then letters, digits, dots, dashes and underscores, 100 at most
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// Whether the text can name a pet's folder, so it never reaches outside the folder of pets
func Valid(name string) bool {
	return validName.MatchString(name) && !strings.Contains(name, "..")
}

// The pet of the name, ErrNoPet when the folder holds no pet folder of that name. A pet whose pet.json does not read or whose sheet is
// missing is an error that says so
func (f Folder) Load(name string) (Pet, error) {
	if !Valid(name) {
		return Pet{}, ErrNoPet
	}
	dir := filepath.Join(string(f), name)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return Pet{}, ErrNoPet
	}
	manifest := NewManifest(name, name, "", "")
	if data, err := os.ReadFile(filepath.Join(dir, ManifestName)); err == nil {
		read, err := ReadManifest(data)
		if err != nil {
			return Pet{}, err
		}
		manifest = read
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Pet{}, err
	}
	sheet := sheetOf(dir, manifest)
	if sheet == "" {
		return Pet{}, fmt.Errorf("the %s folder has no sprite sheet", name)
	}
	title := strings.TrimSpace(manifest.DisplayName())
	if title == "" {
		title = name
	}
	return Pet{Name: name, Title: title, About: strings.TrimSpace(manifest.Description()), Dir: dir, Sheet: sheet, Manifest: manifest}, nil
}

// File of the sheet of a pet's folder: the one pet.json names when it is there, otherwise the first of the usual names that is. Empty for
// none
func sheetOf(dir string, manifest Manifest) string {
	names := sheetNames
	if declared := strings.TrimSpace(manifest.Sheet()); declared != "" && filepath.IsLocal(declared) {
		names = append([]string{declared}, names...)
	}
	for _, name := range names {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
			return file
		}
	}
	return ""
}

// The pets of the folder by name, and the pet folders in it that hold none that can be used. No pets for a folder that is not there
func (f Folder) List() ([]Pet, []Broken, error) {
	entries, err := os.ReadDir(string(f))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var pets []Pet
	var broken []Broken
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !Valid(name) {
			continue
		}
		pet, err := f.Load(name)
		if err != nil {
			broken = append(broken, Broken{Name: name, Dir: filepath.Join(string(f), name), Why: err.Error()})
			continue
		}
		pets = append(pets, pet)
	}
	return pets, broken, nil
}

// Puts a pet into the folder under the name, in place of one of that name: its sheet as a file of the extension given and its pet.json
// naming that file. Written beside the folder first and moved in at once, so a pet is never seen half written
func (f Folder) Add(name string, manifest Manifest, sheet []byte, ext string) (Pet, error) {
	if !Valid(name) {
		return Pet{}, fmt.Errorf("%q is not a valid pet name", name)
	}
	if err := os.MkdirAll(string(f), 0o755); err != nil {
		return Pet{}, err
	}
	ext = strings.ToLower(ext)
	if ext != ".png" && ext != ".webp" && ext != ".gif" && ext != ".jpg" && ext != ".jpeg" {
		ext = ".webp"
	}
	file := "spritesheet" + ext
	stage, err := f.stage(name)
	if err != nil {
		return Pet{}, err
	}
	defer os.RemoveAll(stage)
	data, err := manifest.With(fieldSheet, file).JSON()
	if err != nil {
		return Pet{}, err
	}
	if err := os.WriteFile(filepath.Join(stage, file), sheet, 0o644); err != nil {
		return Pet{}, err
	}
	if err := os.WriteFile(filepath.Join(stage, ManifestName), data, 0o644); err != nil {
		return Pet{}, err
	}
	if err := f.swap(stage, name); err != nil {
		return Pet{}, err
	}
	return f.Load(name)
}

// New empty folder beside the pets, hidden by its dot, a pet is written into before it is moved in
func (f Folder) stage(name string) (string, error) {
	var random [6]byte
	rand.Read(random[:])
	stage := filepath.Join(string(f), "."+name+"-"+hex.EncodeToString(random[:]))
	return stage, os.Mkdir(stage, 0o755)
}

// Moves a written folder in under the name, the pet of that name before it taken out first and removed once the new one is in
func (f Folder) swap(stage, name string) error {
	dir := filepath.Join(string(f), name)
	old := ""
	if _, err := os.Lstat(dir); err == nil {
		old = stage + ".old"
		if err := os.Rename(dir, old); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, dir); err != nil {
		if old != "" {
			os.Rename(old, dir)
		}
		return err
	}
	if old != "" {
		os.RemoveAll(old)
	}
	return nil
}

// Removes the pet of the name, false when the folder holds none of it
func (f Folder) Remove(name string) (bool, error) {
	if !Valid(name) {
		return false, nil
	}
	dir := filepath.Join(string(f), name)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, os.RemoveAll(dir)
}

// Moves the pet of the name into another folder of pets under a new name, its pet.json saying the new one
func (f Folder) Move(name string, into Folder, to string) error {
	pet, err := f.Load(name)
	if err != nil {
		return err
	}
	if !Valid(to) {
		return fmt.Errorf("%q is not a valid pet name", to)
	}
	if err := os.MkdirAll(string(into), 0o755); err != nil {
		return err
	}
	dest := filepath.Join(string(into), to)
	if dest != pet.Dir {
		if _, err := os.Lstat(dest); err == nil {
			return fmt.Errorf("a pet named %s is there already", to)
		}
		if err := os.Rename(pet.Dir, dest); err != nil {
			return err
		}
	}
	data, err := pet.Manifest.With(fieldID, to).JSON()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dest, ManifestName), data, 0o644)
}

// Gives the pet of the name another title, which its pet.json keeps
func (f Folder) Retitle(name, title string) error {
	pet, err := f.Load(name)
	if err != nil {
		return err
	}
	data, err := pet.Manifest.With(fieldDisplayName, title).JSON()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(pet.Dir, ManifestName), data, 0o644)
}

// The pet of the name as a zip holding its folder, as petdex hands pets out: every file of the folder but those whose name starts with a
// dot, under a folder of the pet's name
func (f Folder) Export(name string) ([]byte, error) {
	pet, err := f.Load(name)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(pet.Dir)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for _, entry := range entries {
		if !entry.Type().IsRegular() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(pet.Dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		w, err := archive.CreateHeader(&zip.FileHeader{Name: name + "/" + entry.Name(), Method: zip.Deflate})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(data); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Whether the bytes open as a zip, which a pet handed as a file may be
func Zipped(data []byte) bool {
	return bytes.HasPrefix(data, []byte("PK\x03\x04"))
}

// Unpack returns the pet in a zip, in the format petdex shares pets and Export writes them: its pet.json, its sheet and the sheet file's
// extension. The sheet is the file pet.json gives, otherwise a file with one of the usual names, otherwise the zip's only picture. Files
// are read from the folder that contains pet.json, or from the top.
func Unpack(data []byte) (Manifest, []byte, string, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Manifest{}, nil, "", fmt.Errorf("the file is not a readable zip: %w", err)
	}
	files := map[string]*zip.File{}
	var total uint64
	// The shallowest pet.json, and the top folders the files are in
	manifestAt, tops := "", map[string]bool{}
	for _, file := range archive.File {
		clean := path.Clean(strings.ReplaceAll(file.Name, "\\", "/"))
		if file.FileInfo().IsDir() || !filepath.IsLocal(clean) {
			continue
		}
		total += file.UncompressedSize64
		if file.UncompressedSize64 > zipFileMost || total > zipMost {
			return Manifest{}, nil, "", errors.New("the zip holds more than a pet")
		}
		files[clean] = file
		top, _, nested := strings.Cut(clean, "/")
		if !nested {
			top = "."
		}
		tops[top] = true
		if path.Base(clean) == ManifestName && (manifestAt == "" || strings.Count(clean, "/") < strings.Count(manifestAt, "/")) {
			manifestAt = clean
		}
	}
	root := "."
	switch {
	case manifestAt != "":
		root = path.Dir(manifestAt)
	case len(tops) == 1:
		for top := range tops {
			root = top
		}
	}
	read := func(name string) ([]byte, bool) {
		file, ok := files[path.Join(root, name)]
		if !ok {
			return nil, false
		}
		r, err := file.Open()
		if err != nil {
			return nil, false
		}
		defer r.Close()
		data, err := io.ReadAll(io.LimitReader(r, zipFileMost+1))
		return data, err == nil && len(data) <= zipFileMost
	}
	manifest := NewManifest("", "", "", "")
	if data, ok := read(ManifestName); ok {
		if manifest, err = ReadManifest(data); err != nil {
			return Manifest{}, nil, "", err
		}
	}
	names := slices.Clone(sheetNames)
	if declared := strings.TrimSpace(manifest.Sheet()); declared != "" {
		names = append([]string{declared}, names...)
	}
	for _, name := range names {
		if data, ok := read(name); ok {
			return manifest, data, path.Ext(name), nil
		}
	}
	var pictures []string
	for name := range files {
		if path.Dir(name) == root && slices.Contains([]string{".webp", ".png", ".gif"}, strings.ToLower(path.Ext(name))) {
			pictures = append(pictures, path.Base(name))
		}
	}
	if len(pictures) == 1 {
		if data, ok := read(pictures[0]); ok {
			return manifest, data, path.Ext(pictures[0]), nil
		}
	}
	return Manifest{}, nil, "", errors.New("the zip has no sprite sheet")
}

// Slug returns a folder name for a pet with the title: lower case ASCII letters and digits, every run of anything else a dash, or "pet" for
// a title without any. It keeps at most 200 characters, within the file system's 255-byte name limit with room for a number that tells
// two pets with one title apart.
func Slug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.TrimRight(b.String(), "-")
	if len(slug) > 200 {
		slug = strings.TrimRight(slug[:200], "-")
	}
	if slug == "" {
		return "pet"
	}
	return slug
}

// The name, or the first of it with -2, -3 and on after it, that taken says is free
func Unique(name string, taken func(name string) bool) string {
	for n := 1; ; n++ {
		candidate := name
		if n > 1 {
			candidate = fmt.Sprintf("%s-%d", name, n)
		}
		if !taken(candidate) {
			return candidate
		}
	}
}

// TitleOf returns a short title for a pet from its description: the first three words, each capitalized, with words dropped from the end
// past titleMost characters. It returns "" for an empty description.
func TitleOf(words string) string {
	fields := strings.Fields(words)
	fields = fields[:min(len(fields), 3)]
	for i, word := range fields {
		r, size := utf8.DecodeRuneInString(strings.ToLower(word))
		fields[i] = string(unicode.ToUpper(r)) + strings.ToLower(word)[size:]
	}
	for len(fields) > 1 && utf8.RuneCountInString(strings.Join(fields, " ")) > titleMost {
		fields = fields[:len(fields)-1]
	}
	return strings.Join(fields, " ")
}

// titleMost is the character limit for a title that TitleOf makes from several words. A title is never cut inside a word, so a single
// longer word stays whole.
const titleMost = 28
