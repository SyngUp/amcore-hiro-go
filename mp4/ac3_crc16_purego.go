//go:build purego || (!amd64 && !arm64)

package mp4

func ac3CRC16(data []byte) uint16 {
	return ac3CRC16Generic(data)
}
