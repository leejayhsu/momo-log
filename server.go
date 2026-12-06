package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"momo-poo/components"
	"momo-poo/internal/auth"
	"momo-poo/internal/ratelimit"
	"momo-poo/internal/store"
	"momo-poo/internal/trips"
	"momo-poo/web"
)

const maxLookbackDays = 366

type tripStore interface {
	Create(context.Context, bool, int64) (trips.Trip, error)
	CreateFromDevice(context.Context, time.Time, bool, int64, string) (trips.Trip, bool, error)
	Delete(context.Context, int64) (bool, error)
	List(context.Context, time.Time, time.Time) ([]trips.Trip, error)
	Ping(context.Context) error
}

type pushService interface {
	PublicKey() string
	Subscribe(context.Context, store.PushSubscription) error
	Unsubscribe(context.Context, string) error
	NotifyTrip(context.Context, trips.Trip, *time.Location) error
}

type app struct {
	store        tripStore
	location     *time.Location
	writeLimiter *ratelimit.Limiter
	readLimiter  *ratelimit.Limiter
	now          func() time.Time
	push         pushService
	auth         *auth.Manager
}

func newApp(store tripStore, location *time.Location, writeLimiter, readLimiter *ratelimit.Limiter) *app {
	return &app{store: store, location: location, writeLimiter: writeLimiter, readLimiter: readLimiter, now: time.Now}
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("GET /register", a.registerPage)
	mux.HandleFunc("POST /auth/register/begin", a.beginRegistration)
	mux.HandleFunc("POST /auth/register/finish", a.finishRegistration)
	mux.HandleFunc("POST /auth/login/begin", a.beginLogin)
	mux.HandleFunc("POST /auth/login/finish", a.finishLogin)
	mux.Handle("POST /logout", a.protected(http.HandlerFunc(a.logout)))
	mux.Handle("GET /{$}", a.protected(http.HandlerFunc(a.home)))
	mux.Handle("GET /settings", a.protected(http.HandlerFunc(a.settings)))
	mux.Handle("POST /trips", a.protected(http.HandlerFunc(a.createTripForm)))
	mux.Handle("POST /api/v1/trips", a.protected(http.HandlerFunc(a.createTripAPI)))
	mux.Handle("GET /api/v1/trips", a.protected(http.HandlerFunc(a.listTripsAPI)))
	mux.Handle("DELETE /api/v1/trips/{id}", a.protected(http.HandlerFunc(a.deleteTripAPI)))
	mux.Handle("GET /api/v1/push-config", a.protected(http.HandlerFunc(a.pushConfigAPI)))
	mux.Handle("POST /api/v1/push-subscriptions", a.protected(http.HandlerFunc(a.createPushSubscriptionAPI)))
	mux.Handle("DELETE /api/v1/push-subscriptions", a.protected(http.HandlerFunc(a.deletePushSubscriptionAPI)))
	mux.HandleFunc("GET /healthz", a.health)
	mux.Handle("GET /components/{bundle}", components.ScriptsHandler())
	offlinePage, worker := web.OfflineHandlers()
	mux.Handle("GET /offline", offlinePage)
	mux.Handle("GET /sw.js", worker)
	mux.Handle("GET /static/", http.StripPrefix("/static/", web.StaticHandler()))
	return securityHeaders(recoverRequests(logRequests(mux)))
}

func (a *app) settings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := web.SettingsPage(currentUser(r).Username).Render(r.Context(), w); err != nil {
		log.Printf("render settings: %v", err)
	}
}

func (a *app) home(w http.ResponseWriter, r *http.Request) {
	if !a.allow(w, r, a.readLimiter) {
		a.renderError(w, r, http.StatusTooManyRequests, "Too many refreshes", "Please wait a minute and try again.")
		return
	}
	now := a.now()
	start, end := lookbackRange(now, 2, a.location)
	items, err := a.store.List(r.Context(), start, end)
	if err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Could not load Momo's trips", "Please try again in a moment.")
		return
	}
	data := web.HomePageData{AccountID: currentUser(r).ID, Now: now.In(a.location), RecentTrips: presentTrips(items, a.location)}
	todayStart, _ := lookbackRange(now, 1, a.location)
	for _, item := range items {
		if item.OccurredAt.Before(todayStart) {
			continue
		}
		data.TodayTrips++
		if item.HasPoo {
			data.TodayPoos++
		}
	}
	switch r.URL.Query().Get("recorded") {
	case "poo":
		data.SuccessMessage = "Pee + poo saved at " + now.In(a.location).Format("3:04 PM") + "."
	case "no-poo":
		data.SuccessMessage = "Pee-only trip saved at " + now.In(a.location).Format("3:04 PM") + "."
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := web.HomePage(data).Render(r.Context(), w); err != nil {
		log.Printf("render home: %v", err)
	}
}

func (a *app) createTripForm(w http.ResponseWriter, r *http.Request) {
	if !a.allow(w, r, a.writeLimiter) {
		a.renderError(w, r, http.StatusTooManyRequests, "Too many check-ins", "The daily trip limit has been reached. Try again tomorrow.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		a.renderError(w, r, http.StatusBadRequest, "Invalid check-in", "The trip could not be understood.")
		return
	}
	value := r.PostForm.Get("has_poo")
	if len(r.PostForm["has_poo"]) != 1 || (value != "true" && value != "false") {
		a.renderError(w, r, http.StatusBadRequest, "Invalid check-in", "Choose either poo or no poo.")
		return
	}
	hasPoo := value == "true"
	if _, err := a.createTrip(r.Context(), hasPoo); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Could not save this trip", "Please try again in a moment.")
		return
	}
	recorded := "no-poo"
	if hasPoo {
		recorded = "poo"
	}
	http.Redirect(w, r, "/?recorded="+recorded, http.StatusSeeOther)
}

func (a *app) createTripAPI(w http.ResponseWriter, r *http.Request) {
	if !a.allowJSON(w, r, a.writeLimiter) {
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "content_type", "Content-Type must be application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var input struct {
		HasPoo     *bool      `json:"has_poo"`
		ClientID   string     `json:"client_id"`
		OccurredAt *time.Time `json:"occurred_at"`
		AccountID  string     `json:"account_id"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.HasPoo == nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "body must contain a boolean has_poo field")
		return
	}
	if err := ensureJSONEnd(decoder); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "body must contain exactly one JSON object")
		return
	}
	user := currentUser(r)
	if input.ClientID != "" || input.OccurredAt != nil || input.AccountID != "" {
		// The browser sends 16 random bytes in unpadded base64url.
		key, err := base64.RawURLEncoding.Strict().DecodeString(input.ClientID)
		if err != nil || len(key) != 16 || len(input.ClientID) != 22 ||
			input.OccurredAt == nil || input.OccurredAt.IsZero() || input.AccountID == "" {
			writeAPIError(w, http.StatusBadRequest, "invalid_device_trip", "a device trip requires client_id, occurred_at and account_id")
			return
		}
		if input.AccountID != strconv.FormatInt(user.ID, 10) {
			writeAPIError(w, http.StatusForbidden, "wrong_account", "sign in to the account that logged this trip")
			return
		}
		item, created, err := a.store.CreateFromDevice(r.Context(), *input.OccurredAt, *input.HasPoo, user.ID, input.ClientID)
		switch {
		case err != nil:
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "trip could not be saved")
		case !created:
			w.WriteHeader(http.StatusNoContent)
		default:
			item.Username = user.Username
			a.notifyTrip(r.Context(), item)
			writeJSON(w, http.StatusCreated, apiTrip(item))
		}
		return
	}
	item, err := a.createTrip(r.Context(), *input.HasPoo)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "trip could not be saved")
		return
	}
	writeJSON(w, http.StatusCreated, apiTrip(item))
}

func (a *app) createTrip(ctx context.Context, hasPoo bool) (trips.Trip, error) {
	user, _ := ctx.Value(authUserKey{}).(*auth.User)
	if user == nil {
		user = &auth.User{}
	}
	item, err := a.store.Create(ctx, hasPoo, user.ID)
	if err != nil {
		return trips.Trip{}, err
	}
	item.Username = user.Username
	a.notifyTrip(ctx, item)
	return item, nil
}

func (a *app) notifyTrip(ctx context.Context, item trips.Trip) {
	if a.push != nil {
		pushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		defer cancel()
		if err := a.push.NotifyTrip(pushCtx, item, a.location); err != nil {
			log.Printf("notify trip %d: %v", item.ID, err)
		}
	}
}

func (a *app) pushConfigAPI(w http.ResponseWriter, r *http.Request) {
	if a.push == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "push_unavailable", "push notifications are unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"public_key": a.push.PublicKey()})
}

func (a *app) createPushSubscriptionAPI(w http.ResponseWriter, r *http.Request) {
	if !a.allowJSON(w, r, a.writeLimiter) {
		return
	}
	if a.push == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "push_unavailable", "push notifications are unavailable")
		return
	}
	subscription, ok := decodePushSubscription(w, r)
	if !ok {
		return
	}
	if err := a.push.Subscribe(r.Context(), subscription); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "push subscription could not be saved")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) deletePushSubscriptionAPI(w http.ResponseWriter, r *http.Request) {
	if !a.allowJSON(w, r, a.writeLimiter) {
		return
	}
	if a.push == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "push_unavailable", "push notifications are unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var input struct {
		Endpoint string `json:"endpoint"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || ensureJSONEnd(decoder) != nil || !validPushEndpoint(input.Endpoint) {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "body must contain a valid HTTPS endpoint")
		return
	}
	if err := a.push.Unsubscribe(r.Context(), input.Endpoint); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "push subscription could not be removed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func decodePushSubscription(w http.ResponseWriter, r *http.Request) (store.PushSubscription, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeAPIError(w, http.StatusUnsupportedMediaType, "content_type", "Content-Type must be application/json")
		return store.PushSubscription{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var input struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || ensureJSONEnd(decoder) != nil ||
		!validPushEndpoint(input.Endpoint) || !validPushKey(input.Keys.P256DH, 65) || !validPushKey(input.Keys.Auth, 16) {
		writeAPIError(w, http.StatusBadRequest, "invalid_body", "body must contain a valid Web Push subscription")
		return store.PushSubscription{}, false
	}
	return store.PushSubscription{Endpoint: input.Endpoint, P256DH: input.Keys.P256DH, Auth: input.Keys.Auth}, true
}

func validPushEndpoint(endpoint string) bool {
	if len(endpoint) == 0 || len(endpoint) > 4096 {
		return false
	}
	parsed, err := url.ParseRequestURI(endpoint)
	return err == nil && parsed.Scheme == "https" && parsed.Host != ""
}

func validPushKey(value string, size int) bool {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == size
}

func (a *app) listTripsAPI(w http.ResponseWriter, r *http.Request) {
	if !a.allowJSON(w, r, a.readLimiter) {
		return
	}
	days, err := parseDays(r, 1)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_days", err.Error())
		return
	}
	now := a.now()
	start, end := lookbackRange(now, days, a.location)
	items, err := a.store.List(r.Context(), start, end)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "trips could not be loaded")
		return
	}
	responseItems := make([]any, 0, len(items))
	for _, item := range items {
		responseItems = append(responseItems, apiTrip(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"days": days, "timezone": a.location.String(),
		"start": start.In(a.location).Format(time.RFC3339),
		"end":   end.In(a.location).Format(time.RFC3339), "trips": responseItems,
	})
}

func (a *app) deleteTripAPI(w http.ResponseWriter, r *http.Request) {
	if !a.allowJSON(w, r, a.writeLimiter) {
		return
	}
	id, err := parseTripID(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_id", err.Error())
		return
	}
	deleted, err := a.store.Delete(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "trip could not be deleted")
		return
	}
	if !deleted {
		writeAPIError(w, http.StatusNotFound, "not_found", "trip not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := a.store.Ping(ctx); err != nil {
		http.Error(w, "unhealthy", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func (a *app) renderError(w http.ResponseWriter, r *http.Request, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := web.ErrorPage(web.ErrorPageData{StatusCode: status, Title: title, Message: message}).Render(r.Context(), w); err != nil {
		log.Printf("render error page: %v", err)
	}
}

func (a *app) allow(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter) bool {
	now := a.now()
	result := limiter.Allow(clientIP(r), now)
	setRateHeaders(w, result, now)
	return result.Allowed
}

func (a *app) allowJSON(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter) bool {
	if a.allow(w, r, limiter) {
		return true
	}
	writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded")
	return false
}

func parseDays(r *http.Request, fallback int) (int, error) {
	values, exists := r.URL.Query()["days"]
	if !exists {
		return fallback, nil
	}
	if len(values) != 1 || values[0] == "" {
		return 0, fmt.Errorf("days must be one integer from 1 to %d", maxLookbackDays)
	}
	for _, char := range values[0] {
		if char < '0' || char > '9' {
			return 0, fmt.Errorf("days must be one integer from 1 to %d", maxLookbackDays)
		}
	}
	days, err := strconv.Atoi(values[0])
	if err != nil || days < 1 || days > maxLookbackDays {
		return 0, fmt.Errorf("days must be one integer from 1 to %d", maxLookbackDays)
	}
	return days, nil
}

func parseTripID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("trip ID must be a positive integer")
	}
	return id, nil
}

func lookbackRange(now time.Time, days int, location *time.Location) (time.Time, time.Time) {
	local := now.In(location)
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).AddDate(0, 0, -(days - 1))
	return start.UTC(), now.UTC()
}

func presentTrips(items []trips.Trip, location *time.Location) []web.Trip {
	result := make([]web.Trip, 0, len(items))
	for _, item := range items {
		result = append(result, web.Trip{ID: item.ID, OccurredAt: item.OccurredAt.In(location), HasPoo: item.HasPoo, Username: item.Username})
	}
	return result
}

func apiTrip(item trips.Trip) map[string]any {
	return map[string]any{"id": item.ID, "occurred_at": item.OccurredAt.UTC().Format(time.RFC3339Nano), "has_poo": item.HasPoo, "username": item.Username}
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("trailing JSON value")
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write JSON: %v", err)
	}
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func setRateHeaders(w http.ResponseWriter, result ratelimit.Result, now time.Time) {
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(result.Remaining))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(result.Reset.Unix(), 10))
	if !result.Allowed {
		seconds := max(1, int(result.Reset.Sub(now).Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; worker-src 'self'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func recoverRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("panic serving %s: %v", r.URL.Path, recovered)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s from %s in %s", r.Method, r.URL.RequestURI(), clientIP(r), time.Since(started).Round(time.Millisecond))
	})
}
