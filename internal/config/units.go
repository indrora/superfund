package config

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that unmarshals from TOML strings. It accepts Go
// duration syntax ("90m", "1h30m") plus a leading day count ("1d",
// "7d12h"). "0" means zero.
type Duration time.Duration

// D returns d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

var dayRe = regexp.MustCompile(`^(\d+)d(.*)$`)

// ParseDuration parses the duration syntax described on Duration. Negative
// durations are rejected.
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if s == "0" {
		return 0, nil
	}
	// Signs anywhere ("-1h", "1d-2h", "+3m") are refused outright, so a
	// component can never quietly subtract from another.
	if strings.ContainsAny(s, "+-") {
		return 0, fmt.Errorf("duration %q: signs are not allowed", s)
	}
	// A time.Duration tops out near 292 years. Past that the arithmetic below
	// would wrap around (to a negative, or worse a plausible positive value),
	// so out-of-range values are refused before they're computed.
	const day = 24 * time.Hour
	tooLarge := fmt.Errorf("duration %q is too large (at most %dd)", s, math.MaxInt64/int64(day))
	var total time.Duration
	rest := s
	if m := dayRe.FindStringSubmatch(s); m != nil {
		// m[1] is all digits, so the only possible error is ErrRange.
		days, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || days > math.MaxInt64/int64(day) {
			return 0, tooLarge
		}
		total = time.Duration(days) * day
		rest = m[2]
	}
	if rest != "" {
		// time.ParseDuration reports its own overflow; only the sum is left.
		d, err := time.ParseDuration(rest)
		if err != nil {
			return 0, fmt.Errorf("duration %q: %w", s, err)
		}
		if d > math.MaxInt64-total {
			return 0, tooLarge
		}
		total += d
	}
	return Duration(total), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// MarshalText implements encoding.TextMarshaler. Whole days are written as
// "Nd" so values round-trip in the same style they're usually written.
func (d Duration) MarshalText() ([]byte, error) {
	td := time.Duration(d)
	if td == 0 {
		return []byte("0"), nil
	}
	const day = 24 * time.Hour
	if td%day == 0 {
		return fmt.Appendf(nil, "%dd", td/day), nil
	}
	// Drop zero minutes and seconds: "6h0m0s" → "6h", "1h30m0s" → "1h30m".
	s := td.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return []byte(s), nil
}

func (d Duration) String() string {
	b, _ := d.MarshalText()
	return string(b)
}

// Size is a byte count that unmarshals from TOML strings such as "512",
// "64KiB", "1MiB" or "2GiB". Only binary units are accepted, so "MB" vs
// "MiB" can't be confused.
type Size int64

var sizeRe = regexp.MustCompile(`^(\d+)\s*([A-Za-z]*)$`)

var sizeUnits = map[string]int64{
	"":    1,
	"b":   1,
	"kib": 1 << 10,
	"mib": 1 << 20,
	"gib": 1 << 30,
	"tib": 1 << 40,
}

// ParseSize parses the size syntax described on Size.
func ParseSize(s string) (Size, error) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("size %q: want a number with an optional unit (B, KiB, MiB, GiB, TiB)", s)
	}
	mult, ok := sizeUnits[strings.ToLower(m[2])]
	if !ok {
		return 0, fmt.Errorf("size %q: unknown unit %q (use B, KiB, MiB, GiB or TiB)", s, m[2])
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("size %q: %w", s, err)
	}
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return Size(n * mult), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (sz *Size) UnmarshalText(b []byte) error {
	v, err := ParseSize(string(b))
	if err != nil {
		return err
	}
	*sz = v
	return nil
}

// MarshalText implements encoding.TextMarshaler, using the largest unit that
// divides the value exactly.
func (sz Size) MarshalText() ([]byte, error) {
	v := int64(sz)
	for _, u := range []struct {
		name string
		mult int64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if v != 0 && v%u.mult == 0 {
			return fmt.Appendf(nil, "%d%s", v/u.mult, u.name), nil
		}
	}
	return []byte(strconv.FormatInt(v, 10)), nil
}

func (sz Size) String() string {
	b, _ := sz.MarshalText()
	return string(b)
}
