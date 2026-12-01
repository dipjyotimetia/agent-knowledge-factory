package domain

// ReviewSignal is what a human did to a pull request. Merged is not trusted
// until the default branch head matches MergeSHA. The field names are the
// Temporal payload names and must stay stable.
type ReviewSignal struct {
	Merged      bool
	Rejected    bool
	HeadChanged bool
	MergeSHA    string
	HeadSHA     string
	Reason      string
}
