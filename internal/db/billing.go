package db

// ChargeBilled turns a raw chargeable byte count into billed bytes at a
// rate expressed in thousandths (1500 = 1.5x). carry is the unused remainder
// from the previous batch, also in thousandths, and may be negative when a
// previous batch rounded up. The returned billed value is what to add now.
// Across every batch, the sum of billed equals round(sum(chargeable) * rate),
// with halves rounded away from zero.
func ChargeBilled(chargeable, rateMilli, carry int64) (billed, nextCarry int64) {
	if chargeable < 0 {
		chargeable = 0
	}
	if rateMilli <= 0 {
		rateMilli = 1000
	}
	acc := chargeable*rateMilli + carry
	billed = acc / 1000
	nextCarry = acc % 1000
	if nextCarry < 0 {
		billed--
		nextCarry += 1000
	}
	if nextCarry >= 500 {
		billed++
		nextCarry -= 1000
	}
	return billed, nextCarry
}
