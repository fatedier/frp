package metrics

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Keep both parsers testable on every host.
func procSeconds(stat string, ticks uint64) (float64, error) {
	// Field 2 (comm) may itself contain spaces and closing parentheses.
	end := strings.LastIndexByte(stat, ')')
	if end < 0 || ticks == 0 {
		return 0, fmt.Errorf("invalid process stat or clock frequency")
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 13 {
		return 0, fmt.Errorf("truncated process stat")
	}
	var total float64
	for _, field := range fields[11:13] { // utime and stime, fields 14 and 15
		n, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return 0, err
		}
		total += float64(n)
	}
	return total / float64(ticks), nil
}

// ps reports [[days-]hours:]minutes:seconds[.fraction].
func psSeconds(value string) (float64, error) {
	day, clock, hasDay := strings.Cut(strings.TrimSpace(value), "-")
	var total float64
	if hasDay {
		days, err := strconv.ParseUint(day, 10, 32)
		if err != nil {
			return 0, err
		}
		total = float64(days) * 24
	} else {
		clock = day
	}
	fields := strings.Split(clock, ":")
	if len(fields) < 2 || len(fields) > 3 || (hasDay && len(fields) != 3) {
		return 0, fmt.Errorf("invalid ps CPU time %q", value)
	}
	for i, field := range fields {
		n, err := strconv.ParseFloat(field, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 ||
			(i > 0 && n >= 60) || (i < len(fields)-1 && math.Trunc(n) != n) || (hasDay && i == 0 && n >= 24) {
			return 0, fmt.Errorf("invalid ps CPU time %q", value)
		}
		if i == 0 {
			total += n
		} else {
			total = total*60 + n
		}
	}
	return total, nil
}
