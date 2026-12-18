package hevc

type scanPos struct {
	x, y uint8
}

const (
	scanDiag = iota
	scanHor
	scanVer
	nScanOrders
)

const maxScanLog2 = 5

func buildDiagScan(size int) []scanPos {
	scan := make([]scanPos, 0, size*size)

	for d := range 2*size - 1 {
		for y := min(d, size-1); y >= max(0, d-size+1); y-- {
			scan = append(scan, scanPos{uint8(d - y), uint8(y)})
		}
	}

	return scan
}

func buildHorScan(size int) []scanPos {
	scan := make([]scanPos, 0, size*size)

	for y := range size {
		for x := range size {
			scan = append(scan, scanPos{uint8(x), uint8(y)})
		}
	}

	return scan
}

func buildVerScan(size int) []scanPos {
	scan := make([]scanPos, 0, size*size)

	for x := range size {
		for y := range size {
			scan = append(scan, scanPos{uint8(x), uint8(y)})
		}
	}

	return scan
}

// scanOrders builds ScanOrder[log2BlockSize][scanIdx] of 6.5.
func scanOrders() [maxScanLog2 + 1][nScanOrders][]scanPos {
	var orders [maxScanLog2 + 1][nScanOrders][]scanPos

	for k := range orders {
		size := 1 << k

		orders[k][scanDiag] = buildDiagScan(size)
		orders[k][scanHor] = buildHorScan(size)
		orders[k][scanVer] = buildVerScan(size)
	}

	return orders
}
