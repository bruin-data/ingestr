package arrowutil

import (
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
)

// TimeOfDay returns the time at idx as text, such as 09:30:00, or 09:30:00.123456
// if it has a fraction of a second.
func TimeOfDay(a *array.Time64, idx int) string {
	d := time.Duration(a.Value(idx)) * a.DataType().(*arrow.Time64Type).Unit.Multiplier()
	text := fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	if micros := d.Microseconds() % 1_000_000; micros != 0 {
		text += fmt.Sprintf(".%06d", micros)
	}
	return text
}
