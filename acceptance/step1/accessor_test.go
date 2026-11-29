package acceptance_test

import "github.com/Shiftuia/hostres/contractv1"

// lookupDecoder is the only place of this package that names contractv1.DecoderFor (K-11). Until the
// implementation adds the accessor, this one file is what keeps the package from compiling.
func lookupDecoder(schema string) (func([]byte) (any, error), bool) {
	return contractv1.DecoderFor(schema)
}
