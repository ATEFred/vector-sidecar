// faces.go: real face enrollment, straight to the firmware.
//
// wire-pod's dashboard "add face" fires intent_meet_victor and hopes: the
// firmware onboarding ceremony needs behavior control, and our conversation
// brain (KGSim) constantly grabs/releases it, so the scan silently dies -
// observed live: Vector turns toward you, then nothing, forever.
//
// The firmware has the real machinery: EnableFaceDetection + FindFaces
// (he spins and hunts for faces) + SetFaceToEnroll ("next face I see, name
// it, save, celebrate"). We drive it over a direct gRPC session (robot
// :443, TLS skip-verify, GUID bearer token - same recipe wire-pod's
// botconn uses) while holding behavior control, with the proactive loop
// and games parked for the duration.
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fforchino/vector-go-sdk/pkg/vectorpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type faceTrainer struct {
	mu       sync.Mutex
	busy     bool
	status   string
	lastErr  string
	enrolled []string
}

var faces = &faceTrainer{}

func faceBusy() bool {
	faces.mu.Lock()
	defer faces.mu.Unlock()
	return faces.busy
}

func (f *faceTrainer) setStatus(s string) {
	faces.mu.Lock()
	f.status = s
	faces.mu.Unlock()
	log.Printf("facelearn: %s", s)
}

func (f *faceTrainer) fail(err error) {
	faces.mu.Lock()
	f.lastErr, f.status, f.busy = err.Error(), "error: "+err.Error(), false
	faces.mu.Unlock()
	log.Printf("facelearn: FAILED: %v", err)
}

type guidAuth struct{ token string }

func (a guidAuth) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + a.token}, nil
}
func (guidAuth) RequireTransportSecurity() bool { return true }

func faceDial() (*grpc.ClientConn, vectorpb.ExternalInterfaceClient, error) {
	target, guid := env("FACE_TARGET", ""), env("FACE_GUID", "")
	if target == "" || guid == "" {
		return nil, nil, fmt.Errorf("FACE_TARGET/FACE_GUID not configured")
	}
	conn, err := grpc.Dial(target, //nolint:staticcheck // pinned grpc
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{InsecureSkipVerify: true})),
		grpc.WithPerRPCCredentials(guidAuth{guid}))
	if err != nil {
		return nil, nil, err
	}
	return conn, vectorpb.NewExternalInterfaceClient(conn), nil
}

// takeControl grabs OVERRIDE and returns the live stream plus its cancel.
// Mirrors wire-pod's own bcontrol.go; drained in background so the grant
// stays healthy.
func takeControl(ctx context.Context, cli vectorpb.ExternalInterfaceClient) error {
	bs, err := cli.BehaviorControl(ctx)
	if err != nil {
		return err
	}
	err = bs.Send(&vectorpb.BehaviorControlRequest{
		RequestType: &vectorpb.BehaviorControlRequest_ControlRequest{
			ControlRequest: &vectorpb.ControlRequest{
				Priority: vectorpb.ControlRequest_OVERRIDE_BEHAVIORS,
			},
		},
	})
	if err != nil {
		return err
	}
	for {
		resp, err := bs.Recv()
		if err != nil {
			return err
		}
		if resp.GetControlGrantedResponse() != nil {
			go func() {
				for {
					if _, err := bs.Recv(); err != nil {
						return
					}
				}
			}()
			return nil
		}
	}
}

// Learn walks the full enrollment: wake -> control -> detection -> announce
// -> FindFaces -> on first sighting stop the sweep and say "hold still" ->
// SetFaceToEnroll -> patient verify (the firmware ceremony can take well
// over a minute: live it committed only after our first 25s poll gave up) ->
// "hello NAME". Runs in a goroutine; the console polls the status.
func (f *faceTrainer) Learn(name string) {
	defer func() {
		faces.mu.Lock()
		f.busy = false
		faces.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	esn, err := activeESN()
	if err != nil {
		f.fail(err)
		return
	}

	// Behaviors (FindFaces) are silently ignored while he sleeps: wake
	// first and let wire-pod's wake-window churn settle before we grab
	// control - proven live 2026-12-23.
	f.setStatus("waking him up...")
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	_ = wake(esn, base)
	time.Sleep(11 * time.Second)

	conn, cli, err := faceDial()
	if err != nil {
		f.fail(err)
		return
	}
	defer conn.Close()

	f.setStatus("taking behavior control...")
	if err := takeControl(ctx, cli); err != nil {
		f.fail(fmt.Errorf("behavior control refused: %w", err))
		return
	}
	if _, err := cli.EnableFaceDetection(ctx, &vectorpb.EnableFaceDetectionRequest{Enable: true}); err != nil {
		f.fail(fmt.Errorf("face detection refused: %w", err))
		return
	}
	// EMPTY request = the firmware's full firehose. A whitelist (even with
	// correct-looking snake_case names) yielded ZERO events live - the
	// successful enrollment yesterday ran filterless.
	events, err := cli.EventStream(ctx, &vectorpb.EventRequest{})
	if err != nil {
		f.fail(fmt.Errorf("event stream: %w", err))
		return
	}
	seenCh := make(chan int32, 32)
	go func() {
		for {
			ev, err := events.Recv()
			if err != nil {
				close(seenCh)
				return
			}
			if e := ev.GetEvent(); e != nil {
				if fa := e.GetRobotObservedFace(); fa != nil {
					seenCh <- fa.GetFaceId()
				}
			}
		}
	}()

	// our own session holds control, so we speak on that same session
	sayNow := func(text string) {
		_, _ = cli.SayText(ctx, &vectorpb.SayTextRequest{
			Text: text, UseVectorVoice: true, DurationScalar: 1.0,
		})
	}

	sayNow("Looking for a new face! This one will be called " + name + ".")
	f.setStatus("looking for a face - stand ~40 cm in front, face at camera height")

	// Which face ids genuinely have NAMES right now? Erasing a face clears
	// its name but the firmware tracker keeps recognising the same id
	// (live: Dad erased then instantly "known id 1" again). Ids without a
	// name are re-enrollable.
	named := map[int32]bool{}
	if enr, err := cli.RequestEnrolledNames(ctx, &vectorpb.RequestEnrolledNamesRequest{}); err == nil {
		for _, fa := range enr.GetFaces() {
			if fa.GetName() != "" {
				named[fa.GetFaceId()] = true
			}
		}
	}

	if _, err := cli.FindFaces(ctx, &vectorpb.FindFacesRequest{}); err != nil {
		f.fail(fmt.Errorf("FindFaces: %w", err))
		return
	}

	enrolling := false
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case id, ok := <-seenCh:
			if !ok {
				if enrolling {
					continue // event stream closed during ceremony: verify loop still runs
				}
				f.fail(fmt.Errorf("event stream ended during the scan"))
				return
			}
			if enrolling {
				continue // extra sightings during ceremony: ignore
			}
			if id > 0 && named[id] { // a face with a real name: never overwrite
				f.setStatus(fmt.Sprintf("that is somebody I already know (id %d) - the NEW person steps into view", id))
				continue
			}
			// First sighting: kill the 360 sweep and freeze the moment.
			_, _ = cli.DriveWheels(ctx, &vectorpb.DriveWheelsRequest{
				LeftWheelMmps: 0, RightWheelMmps: 0, LeftWheelMmps2: 0, RightWheelMmps2: 0,
			})
			f.setStatus(fmt.Sprintf("face spotted (id %d) - holding, do not move", id))
			sayNow("Don't move please, I am looking at you.")
			// ObservedId semantics: 0 = the NEXT new face he sees. Works for
			// strangers, but an erased-yet-still-tracked face (known id, no
			// name) would never count as "new" - pass the id explicitly then.
			target := int32(0)
			if id > 0 {
				target = id
			}
			if _, err := cli.SetFaceToEnroll(ctx, &vectorpb.SetFaceToEnrollRequest{
				Name:        name,
				ObservedId:  target,
				SaveToRobot: true,
				SayName:     true,
			}); err != nil {
				f.fail(fmt.Errorf("SetFaceToEnroll: %w", err))
				return
			}
			enrolling = true
			f.setStatus("enrolling " + name + " - stay still until he says hello")
		case <-time.After(3 * time.Second):
			if enrolling {
				// keep the body planted while the ceremony scans
				_, _ = cli.DriveWheels(ctx, &vectorpb.DriveWheelsRequest{
					LeftWheelMmps: 0, RightWheelMmps: 0, LeftWheelMmps2: 0, RightWheelMmps2: 0,
				})
				if done := f.verify(name, cli); done {
					sayNow("Hello " + name + "! I know your face now.")
					cli.EnableFaceDetection(context.Background(), &vectorpb.EnableFaceDetectionRequest{Enable: false})
					return
				}
				continue
			}
			f.setStatus("still searching - move slowly into his view (~40 cm, lit)")
		}
	}
	if enrolling {
		if done := f.verify(name, cli); done {
			sayNow("Hello " + name + "! I know your face now.")
			cli.EnableFaceDetection(context.Background(), &vectorpb.EnableFaceDetectionRequest{Enable: false})
			return
		}
	}
	f.fail(fmt.Errorf("no steady face inside 90s - lighting? distance? camera height?"))
}

// verify polls RequestEnrolledNames (the ceremony outlives old assumptions).
func (f *faceTrainer) verify(name string, cli vectorpb.ExternalInterfaceClient) bool {
	resp, err := cli.RequestEnrolledNames(context.Background(), &vectorpb.RequestEnrolledNamesRequest{})
	if err != nil {
		return false
	}
	names := make([]string, 0, len(resp.GetFaces()))
	for _, fa := range resp.GetFaces() {
		names = append(names, fa.GetName())
	}
	faces.mu.Lock()
	f.enrolled = names
	faces.mu.Unlock()
	for _, n := range names {
		if strings.EqualFold(n, name) {
			f.setStatus("ENROLLED: " + name + " - he knows this face now")
			return true
		}
	}
	return false
}

// validFaceName keeps quotes and shell-ish junk out of the firmware field.
func validFaceName(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 2 && len(s) <= 32 && !strings.ContainsAny(s, "{}|`$<>\"\\\n\r")
}

// StartFaceLearn kicks off a background enrollment.
func (f *faceTrainer) Start(name string) error {
	name = strings.TrimSpace(name)
	if !validFaceName(name) {
		return fmt.Errorf("name must be 2-32 plain characters")
	}
	faces.mu.Lock()
	if f.busy {
		faces.mu.Unlock()
		return fmt.Errorf("already learning a face right now")
	}
	if hsBusy() {
		faces.mu.Unlock()
		return fmt.Errorf("a game is running - stop it first")
	}
	f.busy, f.status, f.lastErr = true, "starting...", ""
	faces.mu.Unlock()
	go f.Learn(name)
	return nil
}

func (f *faceTrainer) Snapshot() map[string]any {
	faces.mu.Lock()
	defer faces.mu.Unlock()
	return map[string]any{
		"busy": f.busy, "status": f.status,
		"last_error": f.lastErr, "enrolled": f.enrolled,
	}
}

// listFaces passes through wire-pod's get_faces (firmware truth).
func listFaces() (string, error) {
	esn, err := activeESN()
	if err != nil {
		return "", err
	}
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	u := base + "/api-sdk/get_faces?serial=" + url.QueryEscape(esn)
	resp, err := proClient.Get(u)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	return string(b), nil
}
