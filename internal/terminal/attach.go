package terminal

// Enter is what a pseudo-terminal takes as the Enter key.
const Enter = "\r"

// Attached is a program the server runs on a pseudo-terminal of its own computer and drives itself, reading what the program prints
// and typing its answers, such as a vendor's sign-in program that only talks to a terminal. It is not one of the agent's terminals: no
// session owns it and no tool reaches it.
type Attached struct {
	*ptyProc
}

// Attach starts argv on a new pseudo-terminal in dir with the environment env. The caller closes what it returns.
func Attach(argv []string, dir string, env []string) (*Attached, error) {
	started, err := startPty(argv, dir, env, 30, 120)
	if err != nil {
		return nil, err
	}
	return &Attached{ptyProc: started}, nil
}
