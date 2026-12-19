package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

func linkDefaults(s Settings) (time.Duration, int, int, int64) {
	ttl, err := time.ParseDuration(s.LinkTTL)
	if err != nil || ttl <= 0 {
		ttl = time.Hour
	}
	b := s.LinkBrowsers
	if b <= 0 {
		b = 5
	}
	c := s.LinkConcurrent
	if c <= 0 {
		c = 2
	}
	m := s.LinkMaxBytes
	if m <= 0 {
		m = 1 << 30
	}
	return ttl, b, c, m
}
func settingRows(s Settings) []string {
	return []string{
		fmt.Sprintf("Warning size · %s", humanSize(s.WarnBytes)),
		fmt.Sprintf("Public link expiry · %s", s.LinkTTL),
		fmt.Sprintf("Public browsers · %d", s.LinkBrowsers),
		fmt.Sprintf("Simultaneous downloads · %d", s.LinkConcurrent),
		fmt.Sprintf("Public maximum · %s", humanSize(s.LinkMaxBytes)),
		"Public Funnel URL · " + s.PublicURL,
		"QR link expiry · " + qrTTL(s).String(),
		"Desktop notifications · " + map[bool]string{false: "on", true: "off"}[s.Quiet],
		"Done",
	}
}
func setSetting(s *Settings, key, value string) error {
	switch key {
	case "warn-bytes":
		n, e := strconv.ParseInt(value, 10, 64)
		if e != nil || n < 1 {
			return fmt.Errorf("warning size must be positive bytes")
		}
		s.WarnBytes = n
	case "link-expiry":
		d, e := time.ParseDuration(value)
		if e != nil || d < time.Minute || d > 7*24*time.Hour {
			return fmt.Errorf("expiry must be 1m to 168h")
		}
		s.LinkTTL = value
	case "link-browsers":
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 || n > 100 {
			return fmt.Errorf("browsers must be 1 to 100")
		}
		s.LinkBrowsers = n
	case "link-concurrent":
		n, e := strconv.Atoi(value)
		if e != nil || n < 1 || n > 100 {
			return fmt.Errorf("simultaneous must be 1 to 100")
		}
		s.LinkConcurrent = n
	case "link-max-bytes":
		n, e := strconv.ParseInt(value, 10, 64)
		if e != nil || n < 1 || n > 10<<30 {
			return fmt.Errorf("public maximum must be 1 byte to 10 GiB")
		}
		s.LinkMaxBytes = n
	case "public-url":
		base, e := publicBase(value)
		if e != nil {
			return e
		}
		s.PublicURL = base
	case "qr-expiry":
		d, e := time.ParseDuration(value)
		if e != nil || d < time.Minute || d > 7*24*time.Hour {
			return fmt.Errorf("QR expiry must be 1m to 168h, like 30m or 2h")
		}
		s.QRTTL = d.String()
	case "notifications":
		switch strings.ToLower(value) {
		case "on", "yes", "true":
			s.Quiet = false
		case "off", "no", "false":
			s.Quiet = true
		default:
			return fmt.Errorf("notifications must be on or off")
		}
	default:
		return fmt.Errorf("unknown setting %q", key)
	}
	if s.LinkConcurrent > s.LinkBrowsers {
		return fmt.Errorf("simultaneous downloads cannot exceed browser limit")
	}
	return nil
}
func settingsCommand(args []string) error {
	s, err := readConfig()
	if err != nil {
		return err
	}
	if len(args) == 3 && args[0] == "set" {
		if err := setSetting(&s, args[1], args[2]); err != nil {
			return err
		}
		return saveConfig(s)
	}
	if len(args) > 0 {
		return fmt.Errorf("usage: send settings [set KEY VALUE]")
	}
	t, err := openTerminal()
	if err != nil {
		for _, row := range settingRows(s) {
			fmt.Println(row)
		}
		return nil
	}
	defer t.close()
	keys := []string{"warn-bytes", "link-expiry", "link-browsers", "link-concurrent", "link-max-bytes", "public-url", "qr-expiry", "notifications"}
	for {
		i, e := t.choose("Sendkit settings", settingRows(s))
		if e != nil {
			return e
		}
		if i == len(keys) {
			return nil
		}
		label := "Value (bytes for sizes):"
		switch keys[i] {
		case "qr-expiry":
			label = "QR expiry (like 30m, 2h):"
		case "notifications":
			label = "Notifications (on/off):"
		}
		v, e := promptLine(t, label)
		if e != nil {
			return e
		}
		next := s
		if e := setSetting(&next, keys[i], v); e != nil {
			fmt.Fprintln(t.tty, e)
			continue
		}
		if e := saveConfig(next); e != nil {
			return e
		}
		s = next
	}
}
