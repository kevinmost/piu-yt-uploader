//go:build !windows

package secrets

type nativeCodec struct{}

func (nativeCodec) Seal(plain []byte) ([]byte, error) {
	return nil, ErrUnsupportedPlatform
}

func (nativeCodec) Open(sealed []byte) ([]byte, error) {
	return nil, ErrUnsupportedPlatform
}

// NativeSupported reports whether native OS secret sealing (Windows DPAPI) is available.
func NativeSupported() bool {
	return false
}
