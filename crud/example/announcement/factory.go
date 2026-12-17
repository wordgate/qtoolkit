package announcement

// Valid returns a row that passes every rule, for tests.
func Valid() Announcement {
	return Announcement{Message: "hello", Brand: "kaitu", MinVersion: "1.2.3", Priority: 3}
}
