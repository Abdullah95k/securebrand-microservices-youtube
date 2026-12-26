package ytparse

// CompareCount says how a page's number compares with a reading's: same;
// close (within 2% or 5, what minutes can add); differs; rounded (on the
// page); missing (from the page only); extra (missing from the reading
// only); absent (missing from both).
func CompareCount(page Count, reading *int64) string {
	switch {
	case !page.OK && reading == nil:
		return "absent"
	case !page.OK:
		return "missing"
	case reading == nil:
		return "extra"
	case !page.Exact:
		return "rounded"
	}
	diff := max(page.Min-*reading, *reading-page.Min)
	switch {
	case diff == 0:
		return "same"
	case diff <= max(5, *reading/50):
		return "close"
	}
	return "differs"
}
