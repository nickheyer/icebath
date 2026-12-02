package tokenizers

import (
	"math"
	"strconv"
)

// Powers of ten from 1e0 to 1e308, each the double nearest it, as serde_json's table holds them
var powersOfTen = func() (table [309]float64) {
	for i := range table {
		table[i], _ = strconv.ParseFloat("1e"+strconv.Itoa(i), 64)
	}
	return table
}()

// A JSON number as serde_json reads it on its default path: the digits gathered into a whole number, then multiplied or divided by a
// power of ten, rounding twice. Hugging Face tokenizers read Unigram scores this way, and the scores decide the best path, so reading them
// correctly rounded would move ids (tokenizers' tk-serialize/src/vendored.rs)
func serdeFloat(literal string) float64 {
	s := literal
	i := 0
	positive := true
	if i < len(s) && s[i] == '-' {
		positive = false
		i++
	}
	var significand uint64
	exponent := 0
	saturated := false
	add := func(digit uint64) bool {
		if significand > (math.MaxUint64-digit)/10 {
			return false
		}
		significand = significand*10 + digit
		return true
	}
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		if saturated {
			exponent++
		} else if !add(uint64(s[i] - '0')) {
			saturated = true
			exponent++
		}
		i++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if !saturated {
				if add(uint64(s[i] - '0')) {
					exponent--
				} else {
					saturated = true
				}
			}
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		negate := false
		if i < len(s) && (s[i] == '-' || s[i] == '+') {
			negate = s[i] == '-'
			i++
		}
		exp := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			if exp < math.MaxInt32/10 {
				exp = exp*10 + int(s[i]-'0')
			}
			i++
		}
		if negate {
			exp = -exp
		}
		exponent += exp
	}
	f := float64(significand)
	for {
		abs := exponent
		if abs < 0 {
			abs = -abs
		}
		if abs < len(powersOfTen) {
			if exponent >= 0 {
				f *= powersOfTen[abs]
				if math.IsInf(f, 0) {
					return math.Copysign(math.Inf(1), boolSign(positive))
				}
			} else {
				f /= powersOfTen[abs]
			}
			break
		}
		if f == 0 {
			break
		}
		if exponent >= 0 {
			return math.Copysign(math.Inf(1), boolSign(positive))
		}
		f /= 1e308
		exponent += 308
	}
	if !positive {
		return -f
	}
	return f
}

func boolSign(positive bool) float64 {
	if positive {
		return 1
	}
	return -1
}
