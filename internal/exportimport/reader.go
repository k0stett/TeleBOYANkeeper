// Package exportimport reads a Telegram Desktop single-chat JSON export
// without extracting an archive or retaining the complete messages array in
// memory.
package exportimport

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	DefaultMaxJSONBytes  int64 = 8 << 30
	DefaultMaxImageBytes int64 = 64 << 20
)

var (
	ErrAmbiguousExport = errors.New("ambiguous Telegram export")
	ErrInvalidExport   = errors.New("invalid Telegram export")
	ErrSymlink         = errors.New("symlinks are not allowed in Telegram exports")
	ErrTooLarge        = errors.New("Telegram export file exceeds configured size limit")
	ErrUnsafePath      = errors.New("unsafe path in Telegram export")
)

// Options bounds the amount of input accepted from an untrusted export. Zero
// values select the package defaults.
type Options struct {
	MaxJSONBytes  int64
	MaxImageBytes int64
}

// Metadata identifies the exported chat.
type Metadata struct {
	Name string
	Type string
	ID   int64
}

// ImageState says whether Telegram Desktop put the referenced image into the
// export. An unavailable image is represented explicitly so an importer can
// refuse to mark a partially exported catalog as ready.
type ImageState string

const (
	ImageLoaded      ImageState = "loaded"
	ImageUnavailable ImageState = "unavailable"
)

// Image is a static image attachment selected from either the photo field or a
// non-GIF image/* file field. For ImageLoaded, Data is a newly owned,
// size-bounded byte slice containing the original exported file. The caller
// owns it and may retain or modify it. For ImageUnavailable, Data and Path are
// empty and UnavailableReason contains Telegram Desktop's placeholder text.
type Image struct {
	Path      string
	MIMEType  string
	MediaType string
	Data      []byte
	State     ImageState

	UnavailableReason string
}

// Message represents every valid entry from the export, not only entries with
// images. Image is nil for service messages, text messages and non-image files.
// MediaError is non-empty when an image attachment was deliberately omitted by
// Telegram Desktop; such a message is still returned so its ID is not lost.
type Message struct {
	ID         int64
	Type       string
	Image      *Image
	MediaError string
}

// Reader is a forward-only iterator over the messages array.
type Reader struct {
	source     exportSource
	jsonFile   io.ReadCloser
	decoder    *json.Decoder
	metadata   Metadata
	seen       rootFields
	maxImage   int64
	inMessages bool
	done       bool
	closed     bool
}

// Open accepts either a directory containing result.json or a ZIP archive.
// ZIP contents are read in place and are never extracted to disk.
func Open(input string, options Options) (*Reader, error) {
	options, err := normalizeOptions(options)
	if err != nil {
		return nil, err
	}
	source, err := openExportSource(input)
	if err != nil {
		return nil, err
	}
	jsonFile, size, err := source.openJSON()
	if err != nil {
		_ = source.Close()
		return nil, err
	}
	if size > options.MaxJSONBytes {
		_ = jsonFile.Close()
		_ = source.Close()
		return nil, fmt.Errorf("%w: result.json is %d bytes (limit %d)", ErrTooLarge, size, options.MaxJSONBytes)
	}

	r := &Reader{
		source:   source,
		jsonFile: jsonFile,
		decoder:  json.NewDecoder(newBoundedReader(jsonFile, options.MaxJSONBytes)),
		maxImage: options.MaxImageBytes,
	}
	if err := r.readRootHeader(); err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

// Metadata returns the chat metadata read from the root of result.json. Open
// reads and validates these fields before it returns.
func (r *Reader) Metadata() Metadata { return r.metadata }

// Next returns the next message. It returns io.EOF after the complete JSON
// document has been consumed and validated.
func (r *Reader) Next() (Message, error) {
	if r.closed {
		return Message{}, os.ErrClosed
	}
	if r.done {
		return Message{}, io.EOF
	}
	if !r.inMessages {
		return Message{}, fmt.Errorf("%w: messages array is not open", ErrInvalidExport)
	}

	if r.decoder.More() {
		var raw wireMessage
		if err := r.decoder.Decode(&raw); err != nil {
			return Message{}, fmt.Errorf("%w: decode message: %v", ErrInvalidExport, err)
		}
		if raw.ID == nil || *raw.ID <= 0 {
			return Message{}, fmt.Errorf("%w: message has invalid or missing id", ErrInvalidExport)
		}
		if raw.Type == nil || *raw.Type == "" {
			return Message{}, fmt.Errorf("%w: message %d has invalid or missing type", ErrInvalidExport, *raw.ID)
		}

		message := Message{ID: *raw.ID, Type: *raw.Type}
		selection := selectImage(raw)
		switch selection.state {
		case imageNotApplicable:
			return message, nil
		case imageUnavailable:
			message.MediaError = selection.reason
			message.Image = &Image{
				MIMEType:          raw.MIMEType,
				MediaType:         raw.MediaType,
				State:             ImageUnavailable,
				UnavailableReason: selection.reason,
			}
			return message, nil
		}
		normalized, err := normalizeRelativePath(selection.value)
		if err != nil {
			return Message{}, fmt.Errorf("message %d image: %w", message.ID, err)
		}
		data, err := r.source.readMedia(normalized, r.maxImage)
		if err != nil {
			return Message{}, fmt.Errorf("message %d image %q: %w", message.ID, normalized, err)
		}
		message.Image = &Image{
			Path:      normalized,
			MIMEType:  raw.MIMEType,
			MediaType: raw.MediaType,
			Data:      data,
			State:     ImageLoaded,
		}
		return message, nil
	}

	if err := r.finishRoot(); err != nil {
		return Message{}, err
	}
	r.done = true
	return Message{}, io.EOF
}

// Close releases the result.json and archive handles. It is idempotent.
func (r *Reader) Close() error {
	if r == nil || r.closed {
		return nil
	}
	r.closed = true
	var errs []error
	if r.jsonFile != nil {
		if err := r.jsonFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if r.source != nil {
		if err := r.source.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type wireMessage struct {
	ID        *int64  `json:"id"`
	Type      *string `json:"type"`
	Photo     string  `json:"photo"`
	File      string  `json:"file"`
	MIMEType  string  `json:"mime_type"`
	MediaType string  `json:"media_type"`

	PhotoSkipReason json.RawMessage `json:"photo_skip_reason"`
	FileSkipReason  json.RawMessage `json:"file_skip_reason"`
}

type rootFields struct {
	name     bool
	typeName bool
	id       bool
	messages bool
}

func (r *Reader) readRootHeader() error {
	token, err := r.decoder.Token()
	if err != nil {
		return fmt.Errorf("%w: read JSON root: %v", ErrInvalidExport, err)
	}
	if token != json.Delim('{') {
		return fmt.Errorf("%w: JSON root must be an object", ErrInvalidExport)
	}

	for r.decoder.More() {
		key, err := nextObjectKey(r.decoder)
		if err != nil {
			return err
		}
		switch key {
		case "name":
			if r.seen.name {
				return duplicateRootField(key)
			}
			r.seen.name = true
			if err := r.decoder.Decode(&r.metadata.Name); err != nil {
				return invalidRootField(key, err)
			}
		case "type":
			if r.seen.typeName {
				return duplicateRootField(key)
			}
			r.seen.typeName = true
			if err := r.decoder.Decode(&r.metadata.Type); err != nil {
				return invalidRootField(key, err)
			}
		case "id":
			if r.seen.id {
				return duplicateRootField(key)
			}
			r.seen.id = true
			if err := r.decoder.Decode(&r.metadata.ID); err != nil {
				return invalidRootField(key, err)
			}
		case "messages":
			if r.seen.messages {
				return duplicateRootField(key)
			}
			if !r.seen.name || !r.seen.typeName || !r.seen.id {
				return fmt.Errorf("%w: root name, type and id must precede messages", ErrInvalidExport)
			}
			r.seen.messages = true
			token, err := r.decoder.Token()
			if err != nil {
				return invalidRootField(key, err)
			}
			if token != json.Delim('[') {
				return fmt.Errorf("%w: root field %q must be an array", ErrInvalidExport, key)
			}
			r.inMessages = true
			return nil
		default:
			if err := skipJSONValue(r.decoder); err != nil {
				return fmt.Errorf("%w: skip root field %q: %v", ErrInvalidExport, key, err)
			}
		}
	}
	return fmt.Errorf("%w: root field %q is missing", ErrInvalidExport, "messages")
}

func (r *Reader) finishRoot() error {
	token, err := r.decoder.Token()
	if err != nil {
		return fmt.Errorf("%w: close messages array: %v", ErrInvalidExport, err)
	}
	if token != json.Delim(']') {
		return fmt.Errorf("%w: messages array is not terminated", ErrInvalidExport)
	}
	r.inMessages = false

	for r.decoder.More() {
		key, err := nextObjectKey(r.decoder)
		if err != nil {
			return err
		}
		switch key {
		case "name", "type", "id", "messages":
			return duplicateRootField(key)
		default:
			if err := skipJSONValue(r.decoder); err != nil {
				return fmt.Errorf("%w: skip root field %q: %v", ErrInvalidExport, key, err)
			}
		}
	}
	token, err = r.decoder.Token()
	if err != nil {
		return fmt.Errorf("%w: close JSON root: %v", ErrInvalidExport, err)
	}
	if token != json.Delim('}') {
		return fmt.Errorf("%w: JSON root is not terminated", ErrInvalidExport)
	}
	var extra json.RawMessage
	if err := r.decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("%w: trailing JSON value", ErrInvalidExport)
		}
		return fmt.Errorf("%w: trailing data: %v", ErrInvalidExport, err)
	}
	return nil
}

func nextObjectKey(decoder *json.Decoder) (string, error) {
	token, err := decoder.Token()
	if err != nil {
		return "", fmt.Errorf("%w: read object key: %v", ErrInvalidExport, err)
	}
	key, ok := token.(string)
	if !ok {
		return "", fmt.Errorf("%w: object key is not a string", ErrInvalidExport)
	}
	return key, nil
}

func skipJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		for decoder.More() {
			if _, err := nextObjectKey(decoder); err != nil {
				return err
			}
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim('}') {
			return fmt.Errorf("object is not terminated")
		}
	case '[':
		for decoder.More() {
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim(']') {
			return fmt.Errorf("array is not terminated")
		}
	default:
		return fmt.Errorf("unexpected delimiter %q", delim)
	}
	return nil
}

func duplicateRootField(field string) error {
	return fmt.Errorf("%w: duplicate root field %q", ErrInvalidExport, field)
}

func invalidRootField(field string, err error) error {
	return fmt.Errorf("%w: invalid root field %q: %v", ErrInvalidExport, field, err)
}

type imageSelectionState uint8

const (
	imageNotApplicable imageSelectionState = iota
	imageAvailable
	imageUnavailable
)

type imageSelection struct {
	state  imageSelectionState
	value  string
	reason string
}

func selectImage(message wireMessage) imageSelection {
	if message.Type == nil || *message.Type != "message" {
		return imageSelection{}
	}
	// Exclusions must precede skip-reason handling: unavailable media that is
	// deliberately outside the static-image catalog must not make an otherwise
	// complete export fail. Telegram Desktop represents animations both as
	// image/gif documents and as media_type=animation (commonly video/mp4).
	if isExcludedMedia(message) {
		return imageSelection{}
	}
	if reason := decodeSkipReason(message.PhotoSkipReason); reason != "" {
		return imageSelection{state: imageUnavailable, reason: "photo: " + reason}
	}
	if message.Photo != "" {
		if isSkippedPlaceholder(message.Photo) {
			return imageSelection{state: imageUnavailable, reason: "photo: " + message.Photo}
		}
		return imageSelection{state: imageAvailable, value: message.Photo}
	}
	mimeType := strings.ToLower(strings.TrimSpace(message.MIMEType))
	if !strings.HasPrefix(mimeType, "image/") || len(mimeType) == len("image/") {
		return imageSelection{}
	}
	if reason := decodeSkipReason(message.FileSkipReason); reason != "" {
		return imageSelection{state: imageUnavailable, reason: "file: " + reason}
	}
	if message.File == "" {
		return imageSelection{}
	}
	if isSkippedPlaceholder(message.File) {
		return imageSelection{state: imageUnavailable, reason: "file: " + message.File}
	}
	return imageSelection{state: imageAvailable, value: message.File}
}

func isExcludedMedia(message wireMessage) bool {
	mediaType := strings.ToLower(strings.TrimSpace(message.MediaType))
	if mediaType == "sticker" || mediaType == "animation" {
		return true
	}
	mimeType := strings.ToLower(strings.TrimSpace(message.MIMEType))
	if mimeType == "image/gif" || strings.HasPrefix(mimeType, "image/gif;") {
		return true
	}
	filePath := strings.TrimSpace(message.File)
	return strings.EqualFold(path.Ext(filePath), ".gif")
}

func decodeSkipReason(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err == nil {
		return compact.String()
	}
	return strings.TrimSpace(string(raw))
}

func isSkippedPlaceholder(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.Contains(value, "file not included") ||
		strings.Contains(value, "file exceeds maximum size") ||
		strings.Contains(value, "change data exporting settings to download")
}

func normalizeOptions(options Options) (Options, error) {
	if options.MaxJSONBytes == 0 {
		options.MaxJSONBytes = DefaultMaxJSONBytes
	}
	if options.MaxImageBytes == 0 {
		options.MaxImageBytes = DefaultMaxImageBytes
	}
	if options.MaxJSONBytes < 1 || options.MaxJSONBytes == math.MaxInt64 {
		return Options{}, fmt.Errorf("MaxJSONBytes must be between 1 and %d", int64(math.MaxInt64-1))
	}
	if options.MaxImageBytes < 1 || options.MaxImageBytes == math.MaxInt64 {
		return Options{}, fmt.Errorf("MaxImageBytes must be between 1 and %d", int64(math.MaxInt64-1))
	}
	return options, nil
}

type boundedReader struct {
	reader    io.Reader
	remaining int64
	exceeded  bool
}

func newBoundedReader(reader io.Reader, limit int64) *boundedReader {
	return &boundedReader{reader: reader, remaining: limit}
}

func (r *boundedReader) Read(buffer []byte) (int, error) {
	if r.exceeded {
		return 0, ErrTooLarge
	}
	if r.remaining == 0 {
		var probe [1]byte
		n, err := r.reader.Read(probe[:])
		if n > 0 {
			r.exceeded = true
			return 0, ErrTooLarge
		}
		return 0, err
	}
	if int64(len(buffer)) > r.remaining {
		buffer = buffer[:r.remaining]
	}
	n, err := r.reader.Read(buffer)
	r.remaining -= int64(n)
	return n, err
}

type exportSource interface {
	openJSON() (io.ReadCloser, int64, error)
	readMedia(normalizedPath string, maxBytes int64) ([]byte, error)
	Close() error
}

func openExportSource(input string) (exportSource, error) {
	if strings.TrimSpace(input) == "" {
		return nil, fmt.Errorf("export path is empty")
	}
	absolute, err := filepath.Abs(input)
	if err != nil {
		return nil, fmt.Errorf("resolve export path: %w", err)
	}
	if err := rejectSymlinkComponents(absolute); err != nil {
		return nil, err
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return nil, fmt.Errorf("inspect export path: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %q", ErrSymlink, input)
	}
	if info.IsDir() {
		return newDirectorySource(absolute)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("export path %q is neither a directory nor a regular ZIP file", input)
	}
	return newZIPSource(absolute)
}

type directorySource struct {
	root       string
	resultPath string
	mediaRoot  string
}

func newDirectorySource(root string) (*directorySource, error) {
	var candidates []string
	err := filepath.WalkDir(root, func(filePath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if filePath != root && entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlink, filePath)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%w: non-regular entry %q", ErrInvalidExport, filePath)
		}
		relative, err := filepath.Rel(root, filePath)
		if err != nil {
			return err
		}
		if isResultCandidate(filepath.ToSlash(relative)) {
			candidates = append(candidates, filePath)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("inspect export directory: %w", err)
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: result.json was not found", ErrInvalidExport)
	}
	if len(candidates) != 1 {
		return nil, fmt.Errorf("%w: found %d result.json candidates", ErrAmbiguousExport, len(candidates))
	}
	return &directorySource{
		root:       root,
		resultPath: candidates[0],
		mediaRoot:  filepath.Dir(candidates[0]),
	}, nil
}

func (s *directorySource) openJSON() (io.ReadCloser, int64, error) {
	return openRegularFile(s.resultPath)
}

func (s *directorySource) readMedia(normalizedPath string, maxBytes int64) ([]byte, error) {
	target := filepath.Join(s.mediaRoot, filepath.FromSlash(normalizedPath))
	if err := rejectSymlinkComponentsFrom(s.mediaRoot, target); err != nil {
		return nil, err
	}
	file, size, err := openRegularFile(target)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if size > maxBytes {
		return nil, fmt.Errorf("%w: image is %d bytes (limit %d)", ErrTooLarge, size, maxBytes)
	}
	return readAllBounded(file, maxBytes)
}

func (s *directorySource) Close() error { return nil }

type zipSource struct {
	archive   *zip.ReadCloser
	entries   map[string]*zip.File
	result    *zip.File
	mediaRoot string
}

func newZIPSource(filename string) (*zipSource, error) {
	archive, err := zip.OpenReader(filename)
	if err != nil {
		return nil, fmt.Errorf("open export ZIP: %w", err)
	}
	source := &zipSource{archive: archive, entries: make(map[string]*zip.File)}
	var candidates []*zip.File
	for _, entry := range archive.File {
		normalized, err := normalizeArchiveEntry(entry.Name)
		if err != nil {
			_ = archive.Close()
			return nil, fmt.Errorf("ZIP entry %q: %w", entry.Name, err)
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			_ = archive.Close()
			return nil, fmt.Errorf("%w: ZIP entry %q", ErrSymlink, entry.Name)
		}
		if !entry.FileInfo().IsDir() && !entry.Mode().IsRegular() {
			_ = archive.Close()
			return nil, fmt.Errorf("%w: non-regular ZIP entry %q", ErrInvalidExport, entry.Name)
		}
		if previous, exists := source.entries[normalized]; exists {
			_ = archive.Close()
			return nil, fmt.Errorf("%w: duplicate ZIP path %q (%q and %q)", ErrAmbiguousExport, normalized, previous.Name, entry.Name)
		}
		source.entries[normalized] = entry
		if !entry.FileInfo().IsDir() && isResultCandidate(normalized) {
			candidates = append(candidates, entry)
		}
	}
	if len(candidates) == 0 {
		_ = archive.Close()
		return nil, fmt.Errorf("%w: result.json was not found", ErrInvalidExport)
	}
	if len(candidates) != 1 {
		_ = archive.Close()
		return nil, fmt.Errorf("%w: found %d result.json candidates", ErrAmbiguousExport, len(candidates))
	}
	resultName, _ := normalizeArchiveEntry(candidates[0].Name)
	source.result = candidates[0]
	source.mediaRoot = path.Dir(resultName)
	if source.mediaRoot == "." {
		source.mediaRoot = ""
	}
	return source, nil
}

func (s *zipSource) openJSON() (io.ReadCloser, int64, error) {
	reader, err := s.result.Open()
	if err != nil {
		return nil, 0, fmt.Errorf("open result.json in ZIP: %w", err)
	}
	if s.result.UncompressedSize64 > math.MaxInt64 {
		_ = reader.Close()
		return nil, 0, fmt.Errorf("%w: result.json size cannot be represented", ErrTooLarge)
	}
	return reader, int64(s.result.UncompressedSize64), nil
}

func (s *zipSource) readMedia(normalizedPath string, maxBytes int64) ([]byte, error) {
	entryName := normalizedPath
	if s.mediaRoot != "" {
		entryName = path.Join(s.mediaRoot, normalizedPath)
	}
	entry, ok := s.entries[entryName]
	if !ok || entry.FileInfo().IsDir() {
		return nil, fmt.Errorf("image file does not exist")
	}
	if entry.UncompressedSize64 > uint64(maxBytes) {
		return nil, fmt.Errorf("%w: image is %d bytes (limit %d)", ErrTooLarge, entry.UncompressedSize64, maxBytes)
	}
	reader, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("open ZIP image: %w", err)
	}
	defer reader.Close()
	return readAllBounded(reader, maxBytes)
}

func (s *zipSource) Close() error { return s.archive.Close() }

func openRegularFile(filename string) (*os.File, int64, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("%w: %q", ErrSymlink, filename)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%w: %q is not a regular file", ErrInvalidExport, filename)
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, 0, err
	}
	return file, info.Size(), nil
}

func readAllBounded(reader io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: image exceeds %d bytes", ErrTooLarge, maxBytes)
	}
	return data, nil
}

func normalizeRelativePath(value string) (string, error) {
	if value == "" || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: empty path", ErrUnsafePath)
	}
	value = strings.ReplaceAll(value, `\`, "/")
	if strings.HasPrefix(value, "/") || hasWindowsVolume(value) {
		return "", fmt.Errorf("%w: absolute path %q", ErrUnsafePath, value)
	}
	for _, component := range strings.Split(value, "/") {
		if component == ".." {
			return "", fmt.Errorf("%w: traversal component in %q", ErrUnsafePath, value)
		}
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q escapes the export", ErrUnsafePath, value)
	}
	for _, component := range strings.Split(clean, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("%w: invalid component in %q", ErrUnsafePath, value)
		}
	}
	return clean, nil
}

func normalizeArchiveEntry(value string) (string, error) {
	if value == "" || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: empty ZIP path", ErrUnsafePath)
	}
	isDirectory := strings.HasSuffix(value, "/") || strings.HasSuffix(value, `\`)
	clean, err := normalizeRelativePath(strings.TrimSuffix(strings.TrimSuffix(value, "/"), `\`))
	if err != nil {
		return "", err
	}
	if isDirectory {
		return clean + "/", nil
	}
	return clean, nil
}

func hasWindowsVolume(value string) bool {
	return len(value) >= 2 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) && value[1] == ':'
}

func isResultCandidate(normalized string) bool {
	normalized = strings.TrimSuffix(normalized, "/")
	parts := strings.Split(normalized, "/")
	return (len(parts) == 1 || len(parts) == 2) && parts[len(parts)-1] == "result.json"
}

func rejectSymlinkComponents(filename string) error {
	clean := filepath.Clean(filename)
	volume := filepath.VolumeName(clean)
	remainder := strings.TrimPrefix(clean, volume)
	current := volume + string(filepath.Separator)
	for _, component := range strings.Split(remainder, string(filepath.Separator)) {
		if component == "" {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspect path component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlink, current)
		}
	}
	return nil
}

func rejectSymlinkComponentsFrom(root, target string) error {
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %q escapes %q", ErrUnsafePath, target, root)
	}
	current := root
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", ErrSymlink, current)
		}
	}
	return nil
}
