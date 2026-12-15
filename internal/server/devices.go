package server

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

const (
	maxDeviceTokenLen = 400
	maxBundleIDLen    = 255

	// deviceSweepEvery is how often Server.loop cleans device tokens.
	deviceSweepEvery = time.Hour
	// deviceStaleAfter drops tokens the app has not registered for this long.
	deviceStaleAfter = 60 * 24 * time.Hour
	// liveActivityGrace keeps a Live Activity token after its run ends, so
	// the final "end" push can still reach it.
	liveActivityGrace = 10 * time.Minute
)

var (
	hexToken = regexp.MustCompile(`^[0-9a-fA-F]+$`)
	bundleID = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
)

// validDeviceToken checks a token from the body or the path and returns it
// lowercased.
func validDeviceToken(tok string) (string, error) {
	switch {
	case tok == "":
		return "", errors.New("token is required")
	case len(tok) > maxDeviceTokenLen:
		return "", fmt.Errorf("token: longer than %d characters", maxDeviceTokenLen)
	case !hexToken.MatchString(tok):
		return "", errors.New("token: must be hex")
	}
	return strings.ToLower(tok), nil
}

// validateDevice checks a registration and fills its defaults (kind, token
// lowercase). It does not look at the run.
func validateDevice(in *protocol.DeviceRegistration) error {
	tok, err := validDeviceToken(in.Token)
	if err != nil {
		return err
	}
	in.Token = tok
	switch in.Platform {
	case protocol.DevicePlatformIOS, protocol.DevicePlatformMacOS:
	default:
		return fmt.Errorf("platform: must be %s or %s", protocol.DevicePlatformIOS, protocol.DevicePlatformMacOS)
	}
	switch in.Environment {
	case protocol.DeviceEnvSandbox, protocol.DeviceEnvProduction:
	default:
		return fmt.Errorf("environment: must be %s or %s", protocol.DeviceEnvSandbox, protocol.DeviceEnvProduction)
	}
	if in.Kind == "" {
		in.Kind = protocol.DeviceKindDevice
	}
	switch in.Kind {
	case protocol.DeviceKindDevice, protocol.DeviceKindLiveActivity, protocol.DeviceKindPushToStart:
	default:
		return fmt.Errorf("kind: must be %s, %s or %s", protocol.DeviceKindDevice, protocol.DeviceKindLiveActivity, protocol.DeviceKindPushToStart)
	}
	switch {
	case in.BundleID == "":
		return errors.New("bundle_id is required")
	case len(in.BundleID) > maxBundleIDLen:
		return fmt.Errorf("bundle_id: longer than %d characters", maxBundleIDLen)
	case !bundleID.MatchString(in.BundleID):
		return errors.New("bundle_id: only letters, digits, '.' and '-'")
	}
	if in.Kind == protocol.DeviceKindLiveActivity && in.RunID == "" {
		return errors.New("run_id is required with kind=liveactivity")
	}
	if in.Kind != protocol.DeviceKindLiveActivity && in.RunID != "" {
		return errors.New("run_id: only allowed with kind=liveactivity")
	}
	if in.PreviousToken != "" {
		if in.Kind != protocol.DeviceKindLiveActivity {
			return errors.New("previous_token: only allowed with kind=liveactivity")
		}
		prev, err := validDeviceToken(in.PreviousToken)
		if err != nil {
			return errors.New("previous_" + err.Error())
		}
		in.PreviousToken = prev
	}
	return nil
}

// hRegisterDevice: POST /api/devices — upsert a push token (204).
func (s *Server) hRegisterDevice(w http.ResponseWriter, r *http.Request) {
	var in protocol.DeviceRegistration
	if err := decode(r, &in); err != nil {
		httpErr(w, 400, "invalid json: "+err.Error())
		return
	}
	if err := validateDevice(&in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	var run *protocol.Run
	if in.Kind == protocol.DeviceKindLiveActivity {
		var err error
		run, err = s.store.GetRun(in.RunID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			httpErr(w, 404, "run_id: run not found")
			return
		case err != nil:
			httpErr(w, 500, err.Error())
			return
		case protocol.Terminal(run.Status):
			httpErr(w, 409, "run_id: run already "+run.Status)
			return
		}
	}
	d := store.Device{Token: in.Token, Platform: in.Platform, Environment: in.Environment,
		BundleID: in.BundleID, Kind: in.Kind, RunID: in.RunID}
	replaced, err := s.store.ReplaceDevice(d, in.PreviousToken, time.Now())
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("device registered", "token", tokenPrefix(in.Token), "platform", in.Platform, "kind", in.Kind, "run", in.RunID,
		"replaced", replaced)
	if run != nil {
		// The activity may have been started from a stale run: bring it to
		// the current state.
		s.liveActivityRegistered(run, d)
	}
	w.WriteHeader(http.StatusNoContent)
}

// hDeleteDevice: DELETE /api/devices/{token} — logout; idempotent (204).
func (s *Server) hDeleteDevice(w http.ResponseWriter, r *http.Request) {
	tok, err := validDeviceToken(r.PathValue("token"))
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if _, err := s.store.DeleteDevice(tok); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// tokenPrefix is what may be logged of a push token.
func tokenPrefix(tok string) string {
	if len(tok) > 8 {
		return tok[:8] + "…"
	}
	return tok
}

// sweepDevices drops stale device tokens and the Live Activity tokens of
// finished runs, at most once per deviceSweepEvery (and on the first call).
func (s *Server) sweepDevices(now time.Time) {
	if !s.lastDeviceSweep.IsZero() && now.Sub(s.lastDeviceSweep) < deviceSweepEvery {
		return
	}
	s.lastDeviceSweep = now
	if n, err := s.store.SweepStaleDevices(now.Add(-deviceStaleAfter)); err != nil {
		s.log.Error("sweep stale devices", "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "sweep_devices", Message: err.Error()})
	} else if n > 0 {
		s.log.Info("removed stale device tokens", "n", n)
	}
	if n, err := s.store.DeleteFinishedLiveActivities(now.Add(-liveActivityGrace)); err != nil {
		s.log.Error("sweep live activity tokens", "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "sweep_devices", Message: err.Error()})
	} else if n > 0 {
		s.log.Info("removed live activity tokens of finished runs", "n", n)
	}
}
