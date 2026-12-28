//go:build !linux

package blobs

// Su piattaforme senza O_NOFOLLOW resta il controllo Lstat per componente.
const openNoFollowFlag = 0
