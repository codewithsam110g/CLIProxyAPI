//go:build !darwin && !linux

package portalaccess

import "os"

func lockStore(string) (*os.File, error)        { return nil, ErrUnavailable }
func checkLock(*os.File, string) error          { return ErrUnavailable }
func readProtected(string, int) ([]byte, error) { return nil, ErrUnavailable }
func writeProtected(string, []byte) error       { return ErrUnavailable }
