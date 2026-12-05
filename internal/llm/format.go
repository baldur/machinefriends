package llm

import (
	"fmt"
	"strconv"
)

func FormatUSD(c float64) string {
	if c > 0 && c < 0.001 {
		return fmt.Sprintf("$%.5f", c)
	}
	return fmt.Sprintf("$%.4f", c)
}

// Kilo formats a token count: 32768 -> "32k" (context sizes are powers of
// two), 4321 -> "4.3k".
func Kilo(n int) string {
	if n >= 1024 && n%1024 == 0 {
		return strconv.Itoa(n/1024) + "k"
	}
	if n >= 1000 {
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k"
	}
	return strconv.Itoa(n)
}
