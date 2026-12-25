//go:build !unix

package observability

func freeDiskBytes(string) (uint64, error) {
	return 0, errDiskCheckUnsupported
}
