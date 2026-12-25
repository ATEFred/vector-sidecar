// motion.go: safe-by-construction robot movement helpers over wire-pod's
// SDK endpoints. Every command is clamped and every burst ends with an
// explicit stop - the firmware's own cliff/obstacle avoidance still owns
// physical safety, we just never leave the wheels hot.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// conservative limits: this thing plays next to a 6-year-old
const (
	// 110 mm/s was the only PROVEN speed until 2026-12-25 evening: Fred
	// ran a supervised speed-ladder test toward 190 (race stunt, eyes on).
	// Raise-only ceiling; stunts keep their own sane defaults. Never
	// command an unproven speed UNLESS A HUMAN IS WATCHING THIS VERY RACE.
	maxWheelMMps = 190
	// maxBurst was 1500ms until Maya filed a formal complaint ("he moves
	// 10cm and stops") - and she was right: 1.5 s at 110 mm/s is a shuffle,
	// and the clamp silently amputated even the tuned 3500 ms hide-seek
	// glide. Firmware DriveWheels is duration-free; the always-stop design
	// (burst -> wheels 0) is the real safety, not the sleep length.
	// Fred's ruling 2026-12-25: she is a big girl. Eight seconds of robot.
	maxBurst = 8000 * time.Millisecond
)

// dockedNow reports whether he is sitting on his charger, where the
// firmware IGNORES wheel commands (lift and head keep working - which is
// how a "drive" order ends up narrated but never moved). Var for tests.
var dockedNow = func() bool {
	b, err := readBattery()
	return err == nil && b.OnDock
}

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

// burst drives for d (capped), then always stops. Keep-alive inside:
// the firmware watchdog reclaims idle wheels ~1 s after one command, so
// the velocity is re-issued every 300 ms (see driveSustain in actions.go).
func burst(esn string, lw, rw int, d time.Duration) {
	if d > maxBurst {
		d = maxBurst
	}
	for waited := int64(0); waited < d.Milliseconds(); waited += 300 {
		if err := wheels(esn, lw, rw); err != nil {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	_ = wheels(esn, 0, 0)
	time.Sleep(200 * time.Millisecond) // settle
}

// turnInPlace rotates; duration is calibrated on the real robot (GAME_TURN_MS).
func turnInPlace(esn string, ms int) { turnDir(esn, ms, true) }

// turnDir rotates cw (true = clockwise, matching turnInPlace) for ms.
func turnDir(esn string, ms int, cw bool) {
	d := time.Duration(ms) * time.Millisecond
	if cw {
		burst(esn, 90, -90, d)
		return
	}
	burst(esn, -90, 90, d)
}

// --- battery -------------------------------------------------------------
//
// While docked and charging the firmware reports a nonsense level (live:
// "2%" at 4.354 V - full). Volts never lie, so we estimate from voltage
// alongside the firmware number.

type batteryInfo struct {
	Level    int     `json:"level"`
	Volts    float64 `json:"volts"`
	Charging bool    `json:"charging"`
	OnDock   bool    `json:"on_dock"`
	EstPct   int     `json:"estimate_pct"`
	Note     string  `json:"note"`
}

// estimateFromVolts: rough Li-ion curve, deliberately rounded down - a
// battery gauge may only be wrong in one direction.
func estimateFromVolts(v float64) int {
	switch {
	case v >= 4.15:
		return 100
	case v >= 4.05:
		return 85
	case v >= 3.95:
		return 70
	case v >= 3.85:
		return 50
	case v >= 3.75:
		return 30
	case v >= 3.65:
		return 15
	default:
		return 0
	}
}

func readBattery() (batteryInfo, error) {
	esn, err := activeESN()
	if err != nil {
		return batteryInfo{}, err
	}
	base := env("WIREPOD_URL", "http://wire-pod:8080")
	resp, err := proClient.Get(base + "/api-sdk/get_battery?serial=" + url.QueryEscape(esn))
	if err != nil {
		return batteryInfo{}, err
	}
	defer resp.Body.Close()
	var raw struct {
		BatteryLevel int     `json:"battery_level"`
		BatteryVolts float64 `json:"battery_volts"`
		IsCharging   bool    `json:"is_charging"`
		IsOnCharger  bool    `json:"is_on_charger_platform"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&raw); err != nil {
		return batteryInfo{}, err
	}
	b := batteryInfo{
		Level: raw.BatteryLevel, Volts: raw.BatteryVolts,
		Charging: raw.IsCharging, OnDock: raw.IsOnCharger,
	}
	b.EstPct = estimateFromVolts(b.Volts)
	switch {
	case b.OnDock && b.Charging:
		b.Note = "on his dock, charging (firmware % is meaningless while charging - trust the volts)"
	case b.OnDock:
		b.Note = "on his dock, topped up"
	case b.EstPct <= 30:
		b.Note = "out roaming and LOW - send him home"
	default:
		b.Note = "out roaming"
	}
	return b, nil
}

// speakHold speaks over SDK while the CALLER already holds behavior
// control (and waits for the sentence to finish).
func speakHold(esn, base, text string) error {
	sayURL := base + "/api-sdk/say_text?serial=" + url.QueryEscape(esn) + "&text=" + url.QueryEscape(text)
	resp, err := proClient.Get(sayURL)
	if err != nil {
		return fmt.Errorf("say_text: %w", err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	if strings.Contains(strings.ToLower(string(body)), "error") {
		return fmt.Errorf("say_text: %s", strings.TrimSpace(string(body)))
	}
	time.Sleep(speechDuration(text))
	return nil
}

// robotSay takes behavior control, speaks, releases - the sequence proven
// necessary on 2.0.1 (SDK speech is ignored without control).
func robotSay(esn, base, text string) error {
	if err := behaviorControl(esn, base); err != nil {
		return err
	}
	err := speakHold(esn, base, text)
	releaseControl(esn, base)
	return err
}
