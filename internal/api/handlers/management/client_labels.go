package management

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

const (
	clientLabelsFileName     = "client-labels.json"
	maxClientLabelKeyBytes   = 128
	maxClientLabelRunes      = 64
	maxClientLabels          = 512
	maxClientLabelsBodyBytes = 4 << 10
	maxClientLabelsFileBytes = 1 << 20
	clientLabelsTempFileGlob = ".client-labels-*.tmp"
	clientLabelsStorageError = "client labels are unavailable"
)

var errInvalidClientLabel = errors.New("invalid client label")

type clientLabelsFile struct {
	Labels map[string]string `json:"labels"`
}

// clientLabelStore keeps friendly names for client IPs, hosts and caller scopes in
// a small JSON file. The file is loaded on first use and replaced atomically.
type clientLabelStore struct {
	path string

	mu     sync.Mutex
	loaded bool
	labels map[string]string
}

// newClientLabelStore places the store next to the config file, or in authDir when
// the server runs without one.
func newClientLabelStore(configFilePath, authDir string) *clientLabelStore {
	dir := authDir
	if configFilePath != "" {
		dir = filepath.Dir(configFilePath)
	}
	if dir == "" {
		return &clientLabelStore{}
	}
	return &clientLabelStore{path: filepath.Join(dir, clientLabelsFileName)}
}

func hasControlCharacter(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// normalizeClientLabelKey validates a client IP, host name or "scope:<caller_scope>" key.
func normalizeClientLabelKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	switch {
	case key == "" || key == "scope:":
		return "", fmt.Errorf("%w: key is required", errInvalidClientLabel)
	case len(key) > maxClientLabelKeyBytes:
		return "", fmt.Errorf("%w: key is longer than %d bytes", errInvalidClientLabel, maxClientLabelKeyBytes)
	case !utf8.ValidString(raw) || hasControlCharacter(raw):
		return "", fmt.Errorf("%w: key has control or invalid characters", errInvalidClientLabel)
	case strings.ContainsAny(key, `/\`) || strings.Contains(key, ".."):
		return "", fmt.Errorf("%w: key must not contain path elements", errInvalidClientLabel)
	}
	return key, nil
}

func normalizeClientLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if hasControlCharacter(label) {
		return "", fmt.Errorf("%w: label has control characters", errInvalidClientLabel)
	}
	if utf8.RuneCountInString(label) > maxClientLabelRunes {
		return "", fmt.Errorf("%w: label is longer than %d characters", errInvalidClientLabel, maxClientLabelRunes)
	}
	return label, nil
}

// loadLocked reads the file once. An unreadable file stays an error, so a later
// write can never replace labels that were not loaded.
func (s *clientLabelStore) loadLocked() error {
	if s.loaded {
		return nil
	}
	if s.path == "" {
		return errors.New("client label storage has no directory")
	}
	labels := make(map[string]string)
	info, err := os.Stat(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("stat client labels: %w", err)
	case info.Size() > maxClientLabelsFileBytes:
		return fmt.Errorf("client labels file is larger than %d bytes", maxClientLabelsFileBytes)
	default:
		data, errRead := os.ReadFile(s.path)
		if errRead != nil {
			return fmt.Errorf("read client labels: %w", errRead)
		}
		var file clientLabelsFile
		if errDecode := json.Unmarshal(data, &file); errDecode != nil {
			return fmt.Errorf("decode client labels: %w", errDecode)
		}
		maps.Copy(labels, file.Labels)
	}
	s.labels = labels
	s.loaded = true
	return nil
}

func (s *clientLabelStore) writeLocked(labels map[string]string) error {
	data, err := json.MarshalIndent(clientLabelsFile{Labels: labels}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode client labels: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create client labels directory: %w", err)
	}
	// CreateTemp creates the file with mode 0600.
	tmp, err := os.CreateTemp(dir, clientLabelsTempFileGlob)
	if err != nil {
		return fmt.Errorf("create client labels temp file: %w", err)
	}
	defer func() {
		if errRemove := os.Remove(tmp.Name()); errRemove != nil && !errors.Is(errRemove, fs.ErrNotExist) {
			log.WithError(errRemove).Warn("failed to remove client labels temp file")
		}
	}()
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if errClose := tmp.Close(); err == nil {
		err = errClose
	}
	if err != nil {
		return fmt.Errorf("write client labels: %w", err)
	}
	if err = os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("replace client labels: %w", err)
	}
	return nil
}

// List returns a copy of all labels.
func (s *clientLabelStore) List() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return maps.Clone(s.labels), nil
}

// Set stores label for key, or removes the entry when label is empty. Both values
// must already be normalized. Memory changes only after the file was replaced.
func (s *clientLabelStore) Set(key, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	current, exists := s.labels[key]
	if current == label && (exists || label == "") {
		return nil
	}
	if !exists && len(s.labels) >= maxClientLabels {
		return fmt.Errorf("%w: at most %d labels are allowed", errInvalidClientLabel, maxClientLabels)
	}
	next := maps.Clone(s.labels)
	if label == "" {
		delete(next, key)
	} else {
		next[key] = label
	}
	if err := s.writeLocked(next); err != nil {
		return err
	}
	s.labels = next
	return nil
}

func handleClientLabelError(c *gin.Context, err error) {
	if errors.Is(err, errInvalidClientLabel) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	log.WithError(err).Error("client labels storage failed")
	c.JSON(http.StatusInternalServerError, gin.H{"error": clientLabelsStorageError})
}

// ListClientLabels handles GET /v8/management/client-labels.
func (h *Handler) ListClientLabels(c *gin.Context) {
	labels, err := h.clientLabels.List()
	if err != nil {
		handleClientLabelError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"labels": labels})
}

// PutClientLabel handles PUT /v8/management/client-labels/:key. An empty label
// removes the entry.
func (h *Handler) PutClientLabel(c *gin.Context) {
	// Gin matches on the decoded path, so the parameter needs no unescaping.
	key, err := normalizeClientLabelKey(c.Param("key"))
	if err != nil {
		handleClientLabelError(c, err)
		return
	}
	var body struct {
		Label *string `json:"label"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxClientLabelsBodyBytes)
	if errBind := c.ShouldBindJSON(&body); errBind != nil || body.Label == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body must be a JSON object with a string label"})
		return
	}
	label, err := normalizeClientLabel(*body.Label)
	if err == nil {
		err = h.clientLabels.Set(key, label)
	}
	if err != nil {
		handleClientLabelError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"key": key, "label": label})
}

// DeleteClientLabel handles DELETE /v8/management/client-labels/:key.
func (h *Handler) DeleteClientLabel(c *gin.Context) {
	key, err := normalizeClientLabelKey(c.Param("key"))
	if err == nil {
		err = h.clientLabels.Set(key, "")
	}
	if err != nil {
		handleClientLabelError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
