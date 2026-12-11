// motion.go: safe-by-construction robot movement helpers over wire-pod's
// SDK endpoints. Every command is clamped and every burst ends with an
// explicit stop - the firmware's own cliff/obstacle avoidance still owns
// physical safety, we just never leave the wheels hot.
package main

import (
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// conservative limits: this thing plays next to a 6-year-old
const (
	maxWheelMMps = 120                    // ~3x slower than full speed
	maxBurst     = 1500 * time.Millisecond
)

func wheelClamp(v int) int {
	if v > maxWheelMMps {
		return maxWheelMMps
	}
	if v < -maxWheelMMps {
		return -maxWheelMMps
	}
	return v
}

func wheels(esn string, lw, rw int) error {
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	u := fmt.Sprintf("%s/api-sdk/move_wheels?serial=%s&lw=%d&rw=%d",
		base, url.QueryEscape(esn), wheelClamp(lw), wheelClamp(rw))
	resp, err := proClient.Get(u)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// burst drives for d (capped), then always stops.
func burst(esn string, lw, rw int, d time.Duration) {
	if d > maxBurst {
		d = maxBurst
	}
	_ = wheels(esn, lw, rw)
	time.Sleep(d)
	_ = wheels(esn, 0, 0)
	time.Sleep(200 * time.Millisecond) // settle
}

// turnInPlace rotates gently; ~90 degrees empirically (re-tune on the real robot).
func turnInPlace(esn string, ms int) { burst(esn, 70, -70, time.Duration(ms)*time.Millisecond) }

// robotSay takes behavior control, speaks, releases - the sequence proven
// necessary on 2.0.1 (SDK speech is ignored without control).
func robotSay(esn, base, text string) error {
	if err := behaviorControl(esn, base); err != nil {
		return err
	}
	sayURL := base + "/api-sdk/say_text?serial=" + url.QueryEscape(esn) + "&text=" + url.QueryEscape(text)
	resp, err := proClient.Get(sayURL)
	if err != nil {
		releaseControl(esn, base)
		return fmt.Errorf("say_text: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	releaseControl(esn, base)
	if strings.Contains(strings.ToLower(string(body)), "error") {
		return fmt.Errorf("say_text: %s", strings.TrimSpace(string(body)))
	}
	time.Sleep(speechDuration(text))
	return nil
}
