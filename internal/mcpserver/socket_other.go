//go:build !unix

package mcpserver

import "os"

// Ownership cannot be read here, so nothing is taken to be this user's. The
// agent socket is not offered on these platforms (SocketsSupported).
func ownedByUser(os.FileInfo) bool { return false }

func connectionRefused(error) bool { return false }
