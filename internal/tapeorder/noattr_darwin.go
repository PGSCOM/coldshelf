package tapeorder

import "golang.org/x/sys/unix"

// noAttribute is lgetxattr's error for an absent attribute.
const noAttribute = unix.ENOATTR
