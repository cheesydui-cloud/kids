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

// RateMilli stores a user billing rate as thousandths. A missing or
// non-positive rate is the neutral 1x, matching ChargeBilled.
func RateMilli(rate float64) int64 {
	if rate <= 0 {
		return 1000
	}
	// Audit E6 (defense in depth): an absurd rate overflows the
	// float->int64 conversion and can wrap negative, corrupting
	// billed amounts. The API layer refuses rates above 1000 with a
	// 400; this cap keeps direct db callers from manufacturing an
	// overflow either. 1e6 milli = a 1000x rate.
	const maxRateMilli = 1_000_000
	milli := int64(rate*1000 + 0.5)
	if milli > maxRateMilli {
		return maxRateMilli
	}
	if milli <= 0 {
		return 1000
	}
	return milli
}
