// Package lock makes sure that one program at a time uses something. The lock is a file that the operating system
// holds for the program, and frees when the program ends in whatever way, so a crash leaves nothing that has to be
// cleared. The file itself stays.
package lock

import "errors"

// ErrHeld means that another program holds the lock.
var ErrHeld = errors.New("the lock is held by another program")
