//go:build linux

package blobs

import "syscall"

// openNoFollowFlag impedisce di seguire un symlink sull'ultimo componente
// anche se è stato piantato dopo il controllo Lstat (TOCTOU sul file finale).
const openNoFollowFlag = syscall.O_NOFOLLOW
