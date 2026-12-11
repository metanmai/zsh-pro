//go:build linux

package util

// TraversalPath preserves the supplied Linux path for no-follow traversal.
func TraversalPath(path string) (string, error) {
	return path, nil
}
