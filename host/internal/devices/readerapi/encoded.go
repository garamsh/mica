package readerapi

const (
	// MaxEncoded is the most bytes of a picture in H.264, and MaxPiece of one Encoded.
	MaxEncoded = 4 << 20
	MaxPiece   = 256 << 10
)
