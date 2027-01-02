package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/prusa3d/prusa-connect/sdk/accessapi"
	"github.com/prusa3d/prusa-connect/sdk/deviceapi"
	"github.com/prusa3d/prusa-connect/sdk/routesapi"
)

const (
	platesRoute = "/jobs/plates"
	platesLimit = 8
	// Only one page of a device's ended jobs is read, so an image of an older job is not shown.
	platesHistory = 16
	// The list has its own slots, so that it takes none from a review, a start or the route of one device. Each request
	// makes one host call at a time.
	platesSlots   = 2
	platesTimeout = thumbnailTimeout
)

var connectJobID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// plateEntry is one recent confirmed start with an image.
type plateEntry struct {
	device string
	thumbnailEntry
}

// remember adds a confirmed start to the recent ones, dropping the oldest beyond platesLimit. The caller holds c.mu.
func (c *thumbnailCache) remember(device string, entry thumbnailEntry) {
	if !connectJobID.MatchString(entry.hostJob) {
		return
	}
	c.recent = slices.Insert(c.recent, 0, &plateEntry{device: device, thumbnailEntry: entry})
	if len(c.recent) > platesLimit {
		c.recent = slices.Delete(c.recent, platesLimit, len(c.recent))
	}
}

// startedBy returns a snapshot of the principal's recent starts, newest first.
func (c *thumbnailCache) startedBy(principal string) []*plateEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire()
	var started []*plateEntry
	for _, entry := range c.recent {
		if entry.principal == principal {
			started = append(started, entry)
		}
	}
	return started
}

// stillHeld drops every entry that expired, was evicted or was replaced since its snapshot.
func (c *thumbnailCache) stillHeld(entries []*plateEntry) []*plateEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire()
	return slices.DeleteFunc(entries, func(entry *plateEntry) bool { return !slices.Contains(c.recent, entry) })
}

type plateAnswer struct {
	JobID     string `json:"job_id"`
	Thumbnail []byte `json:"thumbnail_png"` // standard padded base64
}

type platesAnswer struct {
	Plates []plateAnswer `json:"plates"`
}

type platesReader interface {
	dispatchJobsGetter
	JobHistory(context.Context, deviceapi.JobHistoryParams) (deviceapi.JobPage, error)
}

// plateRoutes serves GET /jobs/plates: the images of the recent jobs that the user started, for the Jobs listing and a
// job's page. Every request is authorized anew, and nothing is logged.
func plateRoutes(devices deviceGetter, access accessChecker, cache *thumbnailCache) http.Handler {
	slots := make(chan struct{}, platesSlots)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !takeDispatchSlot(slots) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		defer func() { <-slots }()

		ctx, cancel := context.WithTimeout(r.Context(), platesTimeout)
		defer cancel()
		body, status := answerPlates(ctx, r, devices, access, cache)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
}

// answerPlates returns no body with any other status than 200. A job that the user may not see, or that cannot be
// verified, is left out without saying why.
func answerPlates(ctx context.Context, r *http.Request, devices deviceGetter, access accessChecker,
	cache *thumbnailCache) ([]byte, int) {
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
	started := cache.startedBy(principal)
	var verified []*plateEntry
	if len(started) > 0 {
		reader, ok := devices.(platesReader)
		if !ok {
			return nil, http.StatusServiceUnavailable
		}
		byDevice := make(map[string][]*plateEntry)
		for _, entry := range started {
			byDevice[entry.device] = append(byDevice[entry.device], entry)
		}
		matched := make(map[*plateEntry]bool)
		for _, entry := range started { // newest first, so a timeout is not left to map order
			entries, pending := byDevice[entry.device]
			if !pending || ctx.Err() != nil {
				continue
			}
			delete(byDevice, entry.device)
			for _, found := range devicePlates(ctx, devices, reader, access, principal, entry.device, entries) {
				matched[found] = true
			}
		}
		if ctx.Err() != nil {
			return nil, http.StatusServiceUnavailable
		}
		for _, entry := range cache.stillHeld(started) {
			if matched[entry] {
				verified = append(verified, entry)
			}
		}
	}
	answer := platesAnswer{Plates: make([]plateAnswer, 0, len(verified))}
	for _, entry := range verified {
		answer.Plates = append(answer.Plates, plateAnswer{JobID: entry.hostJob, Thumbnail: entry.png})
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}
	return body, http.StatusOK
}

// devicePlates returns the entries of one device whose job the host still lists on it, as the user sees it now. Any
// refusal or failed read yields none.
func devicePlates(ctx context.Context, devices deviceGetter, reader platesReader, access accessChecker,
	principal, id string, entries []*plateEntry) []*plateEntry {
	decision, err := access.Check(ctx, accessapi.CheckParams{
		Subject: principal, Action: "operate", ObjectType: "device", ObjectID: id,
	})
	if err != nil || !decision.Allowed {
		return nil
	}
	device, err := devices.Get(ctx, deviceapi.GetParams{Principal: principal, ID: id})
	if err != nil {
		return nil
	}
	entries = slices.DeleteFunc(slices.Clone(entries), func(entry *plateEntry) bool {
		return !thumbnailDeviceMatches(device, id, entry.thumbnailEntry)
	})
	if len(entries) == 0 {
		return nil
	}
	jobs, err := reader.Jobs(ctx, deviceapi.JobsParams{Principal: principal, ID: id})
	if err != nil {
		return nil
	}
	var rows []deviceapi.Job
	for _, job := range []*deviceapi.Job{jobs.Current, jobs.Last} {
		if job != nil {
			rows = append(rows, *job)
		}
	}
	listed := func(entry *plateEntry) bool {
		return slices.ContainsFunc(rows, func(job deviceapi.Job) bool { return job.ID == entry.hostJob })
	}
	if slices.ContainsFunc(entries, func(entry *plateEntry) bool { return !listed(entry) }) {
		page, err := reader.JobHistory(ctx, deviceapi.JobHistoryParams{Principal: principal, ID: id, Limit: platesHistory})
		if err != nil {
			return nil
		}
		rows = append(rows, page.Items...)
	}
	// The host's row must name the printer's job of the start, and no answer may say otherwise.
	return slices.DeleteFunc(entries, func(entry *plateEntry) bool {
		return !listed(entry) || slices.ContainsFunc(rows, func(job deviceapi.Job) bool {
			return job.ID == entry.hostJob && job.DeviceJobID != entry.deviceJob
		})
	})
}
