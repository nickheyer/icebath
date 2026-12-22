package server

import "os"

// readFlags opens a saved file for reading. A Windows folder holds no FIFO a read could block on.
const readFlags = os.O_RDONLY
