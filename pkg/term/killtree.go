package term

// Descendants returns all live descendant PIDs of pid in breadth-first order, excluding zombie processes.
func Descendants(pid int) []int {
	children := map[int][]int{}
	for child, parent := range Processes() {
		children[parent] = append(children[parent], child)
	}
	seen := map[int]bool{pid: true}
	var out []int
	for queue := []int{pid}; len(queue) > 0; queue = queue[1:] {
		for _, child := range children[queue[0]] {
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
				queue = append(queue, child)
			}
		}
	}
	return out
}

// killTree terminates pid and all descendants across two passes to catch processes forked mid-pass.
func killTree(pid int) {
	for range 2 {
		for _, id := range append([]int{pid}, Descendants(pid)...) {
			killPID(id)
		}
	}
}
