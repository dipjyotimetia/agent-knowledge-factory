package workflows

// Input starts curation for one gap.
type Input struct {
	GapID string
}

// Result is the durable outcome. Published is true only after the merge check.
type Result struct {
	Decision  string
	State     string
	Published bool
	Revision  string
	PRURL     string
}
