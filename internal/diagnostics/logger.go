package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/config"
)

type Redactor struct {
	secrets []string
	current func() *Redactor
}

var credentialPattern = regexp.MustCompile(`m[arcsbx]_[A-Za-z0-9_-]{43}|muse_(?:enroll|worker|portal|download)_[A-Za-z0-9_-]{43}|aaa_muse_ai_[a-f0-9]{64}|(?i:\bBearer[[:space:]]+[A-Za-z0-9._~+/=-]{16,})`)

func RedactWorkerSecrets(value string) string {
	return (&Redactor{}).text(value)
}

func NewRedactor(secrets []string) *Redactor {
	values := append([]string{}, secrets...)
	for _, secret := range secrets {
		encoded, _ := json.Marshal(secret)
		escaped := string(encoded[1 : len(encoded)-1])
		if escaped != secret {
			values = append(values, escaped)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	return &Redactor{secrets: values}
}
func NewLiveRedactor(configuration func() *config.Config) *Redactor {
	type snapshot struct {
		config   *config.Config
		redactor *Redactor
	}
	var cached atomic.Pointer[snapshot]
	return &Redactor{current: func() *Redactor {
		c := configuration()
		if state := cached.Load(); state != nil && state.config == c {
			return state.redactor
		}
		state := &snapshot{c, NewRedactor(c.Secrets())}
		cached.Store(state)
		return state.redactor
	}}
}

func (r *Redactor) Text(value string) string {
	if r.current != nil {
		return r.current().text(value)
	}
	return r.text(value)
}
func (r *Redactor) text(value string) string {
	var spans [][]int
	for offset := 0; offset < len(value); {
		match := credentialPattern.FindStringIndex(value[offset:])
		if match == nil {
			break
		}
		start := offset + match[0]
		spans = append(spans, []int{start, offset + match[1]})
		offset = start + 1
	}
	for _, secret := range r.secrets {
		if secret == "" {
			continue
		}
		for offset := 0; offset < len(value); {
			index := strings.Index(value[offset:], secret)
			if index < 0 {
				break
			}
			start := offset + index
			spans = append(spans, []int{start, start + len(secret)})
			offset = start + 1
		}
	}
	if len(spans) == 0 {
		return value
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var out strings.Builder
	offset := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		i++
		for i < len(spans) && spans[i][0] <= end {
			end = max(end, spans[i][1])
			i++
		}
		out.WriteString(value[offset:start])
		out.WriteString("[REDACTED]")
		offset = end
	}
	out.WriteString(value[offset:])
	return out.String()
}
func (r *Redactor) value(key string, value any) any {
	lower := strings.ToLower(key)
	for _, sensitive := range []string{"password", "authorization", "cookie", "secret", "token", "credential", "enrollment_code"} {
		if strings.Contains(lower, sensitive) {
			return "[REDACTED]"
		}
	}
	if lower == "key" || lower == "api_key" || lower == "client_keys" {
		return "[REDACTED]"
	}
	switch v := value.(type) {
	case string:
		return r.text(v)
	case map[string]any:
		out := map[string]any{}
		var masked []string
		for k, x := range v {
			if r.text(k) == k {
				out[k] = r.value(k, x)
			} else {
				masked = append(masked, k)
			}
		}
		sort.Strings(masked)
		for _, k := range masked {
			base := r.text(k)
			key := base
			for suffix := 2; ; suffix++ {
				if _, exists := out[key]; !exists {
					break
				}
				key = base + "#" + strconv.Itoa(suffix)
			}
			out[key] = r.value(k, v[k])
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = r.value("", x)
		}
		return out
	default:
		return v
	}
}
func (r *Redactor) Replace(groups []string, a slog.Attr) slog.Attr {
	if r.current != nil {
		return r.current().Replace(groups, a)
	}
	if a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey {
		return a
	}
	value := a.Value.Resolve().Any()
	b, err := json.Marshal(value)
	if err != nil {
		return slog.String(r.text(a.Key), "[UNENCODABLE]")
	}
	var plain any
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.UseNumber()
	if decoder.Decode(&plain) != nil {
		return slog.String(r.text(a.Key), "[UNENCODABLE]")
	}
	return slog.Any(r.text(a.Key), r.value(a.Key, plain))
}

type handler struct {
	stdout, capture slog.Handler
	failed          func(error)
	once            *sync.Once
	captureMu       *sync.Mutex
	now             func() time.Time
}

func NewLogger(stdout io.Writer, store io.Writer, level slog.Level, redactor *Redactor, now func() time.Time, failed func(error)) *slog.Logger {
	return slog.New(&handler{stdout: slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: level, ReplaceAttr: redactor.Replace}), capture: slog.NewJSONHandler(store, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: redactor.Replace}), failed: failed, once: &sync.Once{}, captureMu: &sync.Mutex{}, now: now})
}
func (h *handler) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelDebug }
func (h *handler) captureRecord(ctx context.Context, r *slog.Record) error {
	h.captureMu.Lock()
	defer h.captureMu.Unlock()
	r.Time = h.now().UTC()
	return h.capture.Handle(ctx, *r)
}
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if err := h.captureRecord(ctx, &r); err != nil {
		h.once.Do(func() { h.failed(err) })
		return err
	}
	if h.stdout.Enabled(ctx, r.Level) {
		if err := h.stdout.Handle(ctx, r); err != nil {
			h.once.Do(func() { h.failed(err) })
			return err
		}
	}
	return nil
}
func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &handler{stdout: h.stdout.WithAttrs(attrs), capture: h.capture.WithAttrs(attrs), failed: h.failed, once: h.once, captureMu: h.captureMu, now: h.now}
}
func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{stdout: h.stdout.WithGroup(name), capture: h.capture.WithGroup(name), failed: h.failed, once: h.once, captureMu: h.captureMu, now: h.now}
}

func Cause(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return "filesystem_permission_denied"
	}
	if errors.Is(err, syscall.ENOSPC) {
		return "filesystem_capacity_exhausted"
	}
	if errors.Is(err, fs.ErrNotExist) {
		return "filesystem_path_missing"
	}
	return "capture_io_failed"
}

func (r *Redactor) JSON(raw json.RawMessage) (json.RawMessage, error) {
	if r.current != nil {
		return r.current().JSON(raw)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(r.value("", value)); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
