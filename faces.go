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

// Learn walks the full enrollment: control -> face detection on -> FindFaces
// sweep -> wait for steady sightings -> SetFaceToEnroll(next face, SayName)
// -> verify. Runs in a goroutine; the console polls the status.
func (f *faceTrainer) Learn(name string) {
	defer func() {
		faces.mu.Lock()
		f.busy = false
		faces.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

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

	f.setStatus("looking for a face - stand still in front of him (~30-50 cm)")
	ff, err := cli.FindFaces(ctx, &vectorpb.FindFacesRequest{})
	if err != nil {
		f.fail(fmt.Errorf("FindFaces: %w", err))
		return
	}
	_ = ff

	sightings := 0
	deadline := time.Now().Add(75 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case id, ok := <-seenCh:
			if !ok {
				f.fail(fmt.Errorf("event stream ended during the scan"))
				return
			}
			if id > 0 { // someone already recognized: let the NEW person step up
				f.setStatus(fmt.Sprintf("that is somebody I already know (id %d) - new person, step forward", id))
				continue
			}
			sightings++
			f.setStatus(fmt.Sprintf("sighting %d - hold still a moment...", sightings))
			if sightings < 3 {
				continue
			}
			f.setStatus("enrolling as " + name + " (watch the celebration!)")
			if _, err := cli.SetFaceToEnroll(ctx, &vectorpb.SetFaceToEnrollRequest{
				Name:        name,
				ObservedId:  0, // next face he sees: the one he is looking at
				SaveToRobot: true,
				SayName:     true,
			}); err != nil {
				f.fail(fmt.Errorf("SetFaceToEnroll: %w", err))
				return
			}
			time.Sleep(6 * time.Second) // ceremony time
			resp, err := cli.RequestEnrolledNames(context.Background(),
				&vectorpb.RequestEnrolledNamesRequest{})
			if err == nil {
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
						cli.EnableFaceDetection(context.Background(), &vectorpb.EnableFaceDetectionRequest{Enable: false})
						return
					}
				}
			}
			f.fail(fmt.Errorf("firmware did not save the enrollment (faces: %v)",
				resp.GetFaces()))
			return
		case <-time.After(3 * time.Second):
			f.setStatus("still searching... move slowly into his view (~30-50 cm, lit)")
		}
	}
	f.fail(fmt.Errorf("no steady face spotted in 75s - lighting? too close/far?"))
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
