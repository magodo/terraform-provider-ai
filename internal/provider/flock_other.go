//go:build !unix

package provider

func lockFile(string) (func(), error) {
	return func() {}, nil
}
