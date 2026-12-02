package procedure

// SetReceiptPageSize changes the receipt sync page size and returns a restore
// function.
func SetReceiptPageSize(n int) func() {
	old := receiptPageSize
	receiptPageSize = n
	return func() { receiptPageSize = old }
}
