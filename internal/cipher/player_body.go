package cipher

// PlayerBody is a player as YouTube sends it.
type PlayerBody struct {
	JS           string
	URL          string // where it is from
	LastModified string // what YouTube said with it, "" for nothing
	SHA256       string // of JS, in hex
}

// The two scripts of a player that a solver can work with. Both give the same answers.
const (
	VariantMain = "main" // the one that Moombox uses for the player's family (familyVariantPath)
	VariantTV   = "tv"
)

// variantURL is the address of one of the two scripts. For a player with an entry in
// variantOverrides they can be the same one.
func variantURL(playerID, variant string) string {
	if variant != VariantTV {
		return playerURLForID(playerID)
	}
	bare, tcl := splitPlayerID(playerID)
	if tcl {
		return playerVariantURL(bare, tvTCLVariantPath)
	}
	return playerVariantURL(bare, tvVariantPath)
}
