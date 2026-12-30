package cipher

import "context"

// ResolveURLRequest contains the inputs for URL resolution.
type ResolveURLRequest struct {
	StreamURL          string
	PlayerURL          string
	EncryptedSignature string
	SignatureKey       string // default "sig"
	NParam             string
}

// ResolveURLResponse contains the resolved URL.
type ResolveURLResponse struct {
	URL string
}

// Solver answers YouTube's two challenges, the signature and n. Both methods take the
// encrypted value and the ID of the player that it belongs to (PlayerIDFromURL). Moombox
// uses WorkerSolver, which says what its errors are.
type Solver interface {
	Sig(ctx context.Context, playerID, encryptedSig string) (string, error)
	N(ctx context.Context, playerID, encryptedN string) (string, error)
}
