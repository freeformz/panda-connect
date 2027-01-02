package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
	"github.com/skaronator/panda-connect/internal/bambu"
	"github.com/skaronator/panda-connect/internal/x1cdispatch"
	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

const (
	thumbnailTimeout = 5 * time.Second
	// The lookups have their own slots, so that they never take one a review or start needs. Each request makes one host
	// call at a time.
	thumbnailSlots    = 2
	thumbnailDevices  = 8
	thumbnailLifetime = 72 * time.Hour
)

type thumbnailEntry struct {
	principal, serial  string
	epoch              uint64
	hostJob, deviceJob string
	png                []byte
	stored             time.Time
}

// thumbnailCache keeps the image of at most one confirmed start per device, and of the last platesLimit confirmed
// starts of all devices, in memory only. Nothing fills it but a start this process confirmed. Both share the image
// bytes.
type thumbnailCache struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]thumbnailEntry // by device id
	recent  []*plateEntry             // newest first, one per host job, never modified once added
}

func newThumbnailCache() *thumbnailCache {
	return &thumbnailCache{now: time.Now, entries: make(map[string]thumbnailEntry)}
}

// confirm replaces the device's entry after a confirmed start, dropping the earlier image even if this start has none.
// The recent images of other host jobs stay. A nil cache keeps nothing.
func (c *thumbnailCache) confirm(target x1cdispatch.Target, job confirmedJob, result x1cdispatch.Result) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, target.DeviceID)
	c.expire()
	// An image held for the host's row of this start no longer describes it.
	c.recent = slices.DeleteFunc(c.recent, func(held *plateEntry) bool { return held.hostJob == job.host })
	if job.host == "" || job.device != result.JobID || len(result.Thumbnail) == 0 ||
		len(result.Thumbnail) > x1cpreview.ThumbnailMaxBytes {
		return
	}
	if len(c.entries) >= thumbnailDevices {
		oldest := ""
		for id, entry := range c.entries {
			if oldest == "" || entry.stored.Before(c.entries[oldest].stored) {
				oldest = id
			}
		}
		delete(c.entries, oldest)
	}
	entry := thumbnailEntry{principal: target.Principal, serial: target.Serial, epoch: target.Epoch,
		hostJob: job.host, deviceJob: job.device, png: slices.Clone(result.Thumbnail), stored: c.now()}
	c.entries[target.DeviceID] = entry
	c.remember(target.DeviceID, entry)
}

// lookup returns the device's entry. Its image is never modified, only replaced.
func (c *thumbnailCache) lookup(device string) (thumbnailEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire()
	entry, ok := c.entries[device]
	return entry, ok
}

func (c *thumbnailCache) expire() {
	now := c.now()
	for id, entry := range c.entries {
		if now.Sub(entry.stored) >= thumbnailLifetime {
			delete(c.entries, id)
		}
	}
	c.recent = slices.DeleteFunc(c.recent, func(held *plateEntry) bool {
		return now.Sub(held.stored) >= thumbnailLifetime
	})
}

type thumbnailAnswer struct {
	JobID       string `json:"job_id"`
	DeviceJobID string `json:"device_job_id"`
	Current     bool   `json:"current"`
	Thumbnail   []byte `json:"thumbnail_png"` // standard padded base64
}

// thumbnailRoutes serves GET /jobs/{device}/thumbnail: the image of the device's current job, or of its last one while
// it has none, to the user who started it. Every request is authorized anew, and nothing is logged.
func thumbnailRoutes(devices deviceGetter, access accessChecker, cache *thumbnailCache) http.Handler {
	slots := make(chan struct{}, thumbnailSlots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !takeDispatchSlot(slots) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		defer func() { <-slots }()

		ctx, cancel := context.WithTimeout(r.Context(), thumbnailTimeout)
		defer cancel()
		body, status := answerThumbnail(ctx, r, devices, access, cache)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

// answerThumbnail returns an empty object for every miss, and no body with any other status than 200.
func answerThumbnail(ctx context.Context, r *http.Request, devices deviceGetter, access accessChecker,
	cache *thumbnailCache) ([]byte, int) {
	id, ok := thumbnailDeviceID(r.URL.Path)
	if !ok {
		return nil, http.StatusNotFound
	}
	if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.ContentLength != 0 ||
		!exactHeader(r.Header.Values("Accept"), "application/json") {
		return nil, http.StatusBadRequest
	}
	principal := routesapi.PrincipalOf(r)
	if !strings.HasPrefix(principal, "user:") || len(principal) == len("user:") {
		return nil, http.StatusForbidden
	}
	if devices == nil || access == nil || cache == nil {
		return nil, http.StatusServiceUnavailable
	}
	decision, err := access.Check(ctx, accessapi.CheckParams{
		Subject: principal, Action: "operate", ObjectType: "device", ObjectID: id,
	})
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	if !decision.Allowed {
		return nil, http.StatusForbidden
	}
	miss := []byte("{}")
	entry, ok := cache.lookup(id)
	if !ok || entry.principal != principal {
		return miss, http.StatusOK
	}
	device, err := devices.Get(ctx, deviceapi.GetParams{Principal: principal, ID: id})
	if errors.Is(err, deviceapi.ErrDenied) {
		return nil, http.StatusForbidden
	}
	if err != nil {
		return nil, http.StatusConflict
	}
	if !thumbnailDeviceMatches(device, id, entry) {
		return miss, http.StatusOK
	}
	reader, ok := devices.(dispatchJobsGetter)
	if !ok {
		return nil, http.StatusServiceUnavailable
	}
	jobs, err := reader.Jobs(ctx, deviceapi.JobsParams{Principal: principal, ID: id})
	if err != nil {
		return nil, http.StatusConflict
	}
	// A current job hides the last one, whether or not it is the cached one.
	job := jobs.Current
	if job == nil {
		job = jobs.Last
	}
	if job == nil || job.ID != entry.hostJob || job.DeviceJobID != entry.deviceJob {
		return miss, http.StatusOK
	}
	body, err := json.Marshal(thumbnailAnswer{JobID: entry.hostJob, DeviceJobID: entry.deviceJob,
		Current: jobs.Current != nil, Thumbnail: entry.png})
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	return body, http.StatusOK
}

func thumbnailDeviceID(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/jobs/")
	if !ok {
		return "", false
	}
	id, ok := strings.CutSuffix(rest, "/thumbnail")
	return id, ok && deviceID(id)
}

// thumbnailDeviceMatches requires the device the start ran on, on the firmware a start requires, still connected in
// the same epoch with dispatch enabled. Unlike a start, it may be in any printer state.
func thumbnailDeviceMatches(device deviceapi.Device, id string, entry thumbnailEntry) bool {
	var enabled bool
	return device.ID == id && device.Driver == bambu.X1CModuleName && device.Kind == "printer" &&
		device.Vendor == "Bambu Lab" && device.Model == "X1 Carbon" && device.Firmware == "01.12.01.00" &&
		!device.Retired && device.Connected &&
		device.Serial == entry.serial && device.CapabilityEpoch == entry.epoch &&
		decodeStateBool(device.State["/bambu/dispatch_enabled"], &enabled) && enabled
}
