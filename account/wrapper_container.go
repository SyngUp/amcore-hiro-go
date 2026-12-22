package account

import (
	"bytes"
	"crypto/aes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

type wrapperLink struct {
	used []int
	c    byte
}

type wrapperFields struct {
	f1 uint64
	f2 []byte
	f3 []byte
	f4 []byte
	f5 []byte
}

var (
	wrapperTPre = [255]byte{
		0xf2, 0x34, 0xbb, 0x15, 0x61, 0x12, 0xae, 0xad, 0xe7, 0xc8, 0x87, 0xe2, 0x23, 0x86, 0x99, 0x32,
		0xf4, 0x2d, 0xa8, 0x14, 0x23, 0x07, 0xff, 0xeb, 0xf4, 0x98, 0xc3, 0xa1, 0x2b, 0x94, 0x8d, 0x32,
		0xe4, 0x3c, 0xfd, 0x51, 0x35, 0x51, 0xed, 0xf3, 0xf1, 0x8a, 0xd1, 0xf1, 0x3b, 0x84, 0xdb, 0x00,
		0xf4, 0x3d, 0xad, 0x44, 0x32, 0x06, 0xfd, 0xeb, 0xa5, 0x9a, 0xc3, 0xa0, 0x28, 0x94, 0x8b, 0x3f,
		0xe4, 0x3e, 0xf9, 0x51, 0x65, 0x56, 0xed, 0xfd, 0xf4, 0x8a, 0x86, 0xa4, 0x3b, 0x84, 0xdb, 0x2a,
		0xf1, 0x3c, 0xbb, 0x14, 0x3a, 0x12, 0xaf, 0xfb, 0xe7, 0x98, 0xd4, 0xe2, 0x79, 0xd7, 0x99, 0x39,
		0xf0, 0x2d, 0xad, 0x48, 0x23, 0x04, 0xf8, 0xc1, 0xf7, 0x9a, 0xd5, 0xf7, 0x2a, 0x81, 0x89, 0x2a,
		0xa0, 0x3c, 0xbb, 0x45, 0x30, 0x12, 0xf4, 0xf9, 0xe7, 0x9e, 0xdb, 0xe2, 0x7f, 0xd1, 0x99, 0x68,
		0xa0, 0x2d, 0xa9, 0x13, 0x23, 0x02, 0xac, 0xeb, 0xa5, 0x93, 0xc3, 0xa6, 0x7d, 0x94, 0xdc, 0x33,
		0xe4, 0x3c, 0xaa, 0x51, 0x35, 0x00, 0xed, 0xf3, 0xf4, 0x8a, 0xd4, 0xa6, 0x3b, 0x81, 0x81, 0x00,
		0xf4, 0x3d, 0xad, 0x44, 0x32, 0x04, 0xfd, 0xeb, 0xa4, 0xc9, 0xc3, 0xf3, 0x7f, 0x94, 0xdc, 0x6b,
		0xe4, 0x6b, 0xaf, 0x51, 0x60, 0x01, 0xed, 0xf2, 0xa2, 0x8a, 0x82, 0xf0, 0x3b, 0xd1, 0x80, 0x2a,
		0xf7, 0x39, 0xbb, 0x10, 0x62, 0x12, 0xfd, 0xaf, 0xe7, 0xcc, 0xd4, 0xe2, 0x29, 0xd7, 0x99, 0x38,
		0xa1, 0x2d, 0xaa, 0x48, 0x23, 0x56, 0xac, 0xc1, 0xf7, 0x9a, 0xd5, 0xf7, 0x2a, 0x83, 0x89, 0x2a,
		0xa5, 0x3c, 0xbb, 0x41, 0x31, 0x12, 0xa9, 0xf2, 0xe7, 0xcc, 0xd1, 0xe2, 0x7e, 0x85, 0x99, 0x6f,
		0xf1, 0x2d, 0xf8, 0x49, 0x23, 0x03, 0xfd, 0xeb, 0xf4, 0x9b, 0xc3, 0xf5, 0x2d, 0x94, 0xdc,
	}
	wrapperTablesInit = [128]byte{
		0x0a, 0xd6, 0x86, 0xbe, 0x53, 0x73, 0x3c, 0x35, 0x88, 0x29, 0x11, 0x92, 0xaf, 0x9a, 0xd8, 0xe7,
		0x63, 0x3e, 0x0e, 0xde, 0xe1, 0xb8, 0x07, 0x14, 0xd5, 0xf8, 0x0d, 0x67, 0x6c, 0x36, 0xf4, 0x6b,
		0xad, 0x8c, 0x50, 0x5b, 0x10, 0xde, 0x6f, 0x4e, 0xc2, 0x0a, 0x2d, 0xda, 0xc6, 0xf2, 0xbb, 0x0c,
		0x09, 0xfa, 0x6d, 0xc9, 0x25, 0x70, 0x42, 0xc9, 0xdd, 0xa1, 0x5f, 0xc9, 0x6f, 0x07, 0xbf, 0x1b,
		0x30, 0x22, 0x74, 0x30, 0x28, 0x73, 0x30, 0x24, 0x29, 0x30, 0x25, 0x25, 0x30, 0x22, 0x21, 0x30,
		0x26, 0x28, 0x30, 0x23, 0x20, 0x30, 0x76, 0x23, 0x30, 0x21, 0x28, 0x30, 0x27, 0x27, 0x30, 0x25,
		0x20, 0x30, 0x20, 0x72, 0x30, 0x71, 0x29, 0x1a, 0x20, 0x20, 0x26, 0x24, 0x71, 0x74, 0x20, 0x30,
		0x24, 0x20, 0x30, 0x73, 0x24, 0x30, 0x75, 0x71, 0x30, 0x76, 0x75, 0x30, 0x27, 0x22, 0x30, 0x29,
	}
	wrapperMask26 = [26]byte{
		0xbf, 0xbf, 0xbf, 0xb7, 0xb7, 0xb7, 0xb7, 0xbf, 0xbf, 0xbf, 0xbf, 0xf7, 0xf7, 0xf7, 0xf7, 0xff,
		0xff, 0xff, 0xff, 0xf7, 0xf7, 0xf7, 0xf7, 0xff, 0xff, 0xff,
	}
	wrapperA2 = [16]byte{
		0x48, 0xbc, 0xfa, 0x29, 0xe1, 0xc5, 0xcd, 0x59, 0x9a, 0x8e, 0xe7, 0x14, 0x52, 0x7e, 0x9d, 0x52,
	}
	wrapperB2 = [17]byte{
		0x08, 0xf0, 0x42, 0xe8, 0x84, 0x97, 0x0d, 0xc8, 0x46, 0x0e, 0xdd, 0xb7, 0x88, 0x0a, 0x12, 0x83,
		0x7c,
	}
	wrapperC2 = [16]byte{
		0x7c, 0xa2, 0x2b, 0x2f, 0x31, 0x6f, 0x2e, 0xe3, 0xdb, 0x20, 0x99, 0x25, 0x8f, 0xc5, 0xc9, 0x9b,
	}
	wrapperMCA80 = [16]byte{
		0xc4, 0x0d, 0x9b, 0x71, 0x03, 0x32, 0xcd, 0xcb, 0xc7, 0xaa, 0xe3, 0xc2, 0x1b, 0xb4, 0xb9, 0x0a,
	}
	wrapperM5FCF0 = [16]byte{
		0x62, 0x20, 0x33, 0x65, 0x20, 0x38, 0x64, 0x0a, 0x30, 0x30, 0x36, 0x34, 0x63, 0x66, 0x30, 0x20,
	}
	wrapperM5FFD8 = [16]byte{
		0x20, 0x63, 0x64, 0x20, 0x33, 0x66, 0x20, 0x62, 0x31, 0x20, 0x35, 0x32, 0x20, 0x31, 0x38, 0x0a,
	}
	wrapperP1 = [16]byte{
		0x66, 0x20, 0x62, 0x65, 0x20, 0x36, 0x38, 0x0a, 0x30, 0x30, 0x36, 0x34, 0x36, 0x66, 0x30, 0x20,
	}
	wrapperP2 = [16]byte{
		0x32, 0x66, 0x20, 0x61, 0x38, 0x20, 0x64, 0x31, 0x20, 0x39, 0x36, 0x20, 0x34, 0x61, 0x20, 0x36,
	}
	wrapperM1Out = [16]byte{
		0xb2, 0x3b, 0x2c, 0x23, 0xf9, 0x30, 0x65, 0x04, 0xe7, 0xac, 0x16, 0xd0, 0xd1, 0xcc, 0xd9, 0xe0,
	}
	wrapperMutateZT = [64]byte{
		0x1c, 0x45, 0x5d, 0x18, 0x49, 0x5d, 0x1e, 0x49, 0x5d, 0x19, 0x1b, 0x5d, 0x45, 0x44, 0x5d, 0x19,
		0x4a, 0x5d, 0x48, 0x4e, 0x5d, 0x4e, 0x44, 0x77, 0x4d, 0x4d, 0x4b, 0x49, 0x1e, 0x48, 0x4d, 0x5d,
		0x1f, 0x4b, 0x5d, 0x4e, 0x1c, 0x5d, 0x19, 0x1e, 0x5d, 0x18, 0x4c, 0x5d, 0x44, 0x4f, 0x5d, 0x1f,
		0x4c, 0x5d, 0x18, 0x4b, 0x5d, 0x4d, 0x4a, 0x5d, 0x4a, 0x1f, 0x5d, 0x4c, 0x4c, 0x5d, 0x49, 0x4b,
	}

	wrapperFXform = [4][256]byte{
		{
			0x00, 0x9c, 0x09, 0xc0, 0xb4, 0x16, 0x50, 0x71, 0xc9, 0x3f, 0xe6, 0x63, 0x6c, 0x52, 0xa5, 0xe5,
			0xbd, 0x38, 0x41, 0x33, 0x6d, 0xf6, 0x70, 0x7c, 0x37, 0x51, 0xc7, 0x90, 0x44, 0xad, 0x89, 0x98,
			0x66, 0x3b, 0xff, 0x2f, 0xed, 0xb2, 0xc1, 0xfc, 0x27, 0x2b, 0xd2, 0xda, 0x8b, 0x1c, 0x19, 0xa3,
			0x1e, 0xa6, 0x1a, 0x11, 0xe1, 0xa1, 0x25, 0x46, 0x68, 0xf9, 0x05, 0x9a, 0xc8, 0xdf, 0x0a, 0x32,
			0x7d, 0xa7, 0x6e, 0x8c, 0x35, 0x07, 0xef, 0x67, 0x14, 0x01, 0xcd, 0xb9, 0xaf, 0x7a, 0x21, 0x5e,
			0xe0, 0x15, 0x77, 0x94, 0xca, 0xe9, 0xf2, 0x76, 0xc3, 0xa9, 0x49, 0xce, 0x59, 0xd8, 0x9f, 0x87,
			0xf0, 0xf8, 0x26, 0x17, 0x5f, 0x40, 0x4f, 0x2d, 0x4b, 0x3e, 0xfe, 0x4c, 0xbf, 0xb3, 0x99, 0x69,
			0x9d, 0xc2, 0x7b, 0x74, 0x04, 0xd0, 0x06, 0x56, 0x85, 0x23, 0x75, 0xa8, 0xfd, 0x8f, 0xab, 0xae,
			0xb0, 0xc4, 0x64, 0x3c, 0xf7, 0x36, 0xd9, 0x1b, 0xbe, 0x92, 0x91, 0xf5, 0x82, 0xf4, 0xc5, 0x1f,
			0xde, 0x4a, 0x47, 0xbc, 0xba, 0x0b, 0x8e, 0x8a, 0x4d, 0xc6, 0xeb, 0xe2, 0x4e, 0xe8, 0x12, 0x39,
			0x9b, 0x78, 0xb5, 0x18, 0x10, 0xdd, 0x72, 0xec, 0xd6, 0xe4, 0x29, 0xf1, 0x0d, 0x08, 0xcb, 0x7e,
			0xb6, 0xd1, 0x0c, 0xcf, 0x02, 0xfa, 0x2a, 0x57, 0x5a, 0x86, 0x20, 0x55, 0x84, 0x65, 0xea, 0x61,
			0x93, 0x60, 0xd4, 0xd7, 0xcc, 0xac, 0xdb, 0x5d, 0xfb, 0x88, 0x53, 0xa4, 0xb7, 0x6f, 0x8d, 0x34,
			0x30, 0x79, 0x6b, 0xd5, 0xe3, 0x28, 0xee, 0x5c, 0x9e, 0xb8, 0x6a, 0x3a, 0xa2, 0x45, 0xbb, 0x83,
			0x54, 0x42, 0xf3, 0xe7, 0xa0, 0x7f, 0x1d, 0x0e, 0x2c, 0xd3, 0xdc, 0x95, 0x80, 0xaa, 0x03, 0xb1,
			0x73, 0x24, 0x5b, 0x22, 0x43, 0x97, 0x31, 0x81, 0x58, 0x62, 0x2e, 0x3d, 0x0f, 0x13, 0x96, 0x48,
		},
		{
			0x00, 0xd0, 0xa6, 0xba, 0xd1, 0xac, 0x5e, 0x12, 0xb0, 0x9a, 0xf2, 0x9b, 0x39, 0xdd, 0x10, 0x76,
			0x32, 0x50, 0x3f, 0xa7, 0x4d, 0x19, 0xee, 0x0e, 0xf6, 0x93, 0x5b, 0x75, 0x42, 0x52, 0xd5, 0xec,
			0x6c, 0x7e, 0x7d, 0xca, 0xc1, 0x56, 0x03, 0x20, 0x53, 0xbe, 0x30, 0x60, 0xd7, 0xa1, 0xdc, 0xf9,
			0xef, 0x7b, 0xc0, 0xdf, 0x47, 0x35, 0x1f, 0xd9, 0x1d, 0x6b, 0x11, 0x68, 0x3b, 0xb7, 0xb3, 0x0f,
			0x80, 0xf8, 0xc7, 0x85, 0x7f, 0x6e, 0xbf, 0x77, 0x8d, 0xd3, 0xf7, 0xe2, 0x98, 0x40, 0xb1, 0xc8,
			0x90, 0xda, 0x29, 0x54, 0x08, 0xaf, 0x4e, 0xd4, 0xa3, 0x91, 0x0c, 0xf4, 0xfa, 0x34, 0xe4, 0xf5,
			0x17, 0xa8, 0xe1, 0x33, 0x83, 0x5c, 0x62, 0x6f, 0x88, 0x9e, 0x86, 0x5f, 0xea, 0xb4, 0xfc, 0xeb,
			0x8a, 0xa2, 0xb8, 0x38, 0x21, 0xe5, 0x9f, 0xed, 0x4a, 0x1b, 0xd6, 0x6a, 0x78, 0xb2, 0x3c, 0xde,
			0x02, 0xbb, 0x8e, 0xe8, 0x09, 0xa4, 0x2f, 0x44, 0x55, 0x79, 0xd2, 0x22, 0x51, 0x18, 0x69, 0x36,
			0xfd, 0x31, 0xe7, 0x48, 0x06, 0x7a, 0xae, 0x64, 0xc2, 0x9c, 0x15, 0xab, 0xf1, 0xad, 0x8b, 0x61,
			0xa0, 0xe9, 0x57, 0x49, 0x94, 0xc6, 0xfb, 0xcb, 0x4b, 0x41, 0x2c, 0xe3, 0x1e, 0x67, 0x26, 0x59,
			0xb5, 0x6d, 0xe6, 0xc3, 0xbd, 0x0a, 0x04, 0xe0, 0x74, 0xf0, 0x70, 0x73, 0x24, 0x27, 0x9d, 0x28,
			0x5a, 0xcd, 0xa9, 0x1a, 0x97, 0xbc, 0x2e, 0xfe, 0x72, 0x4c, 0x65, 0xdb, 0x82, 0x92, 0x5d, 0x3e,
			0x46, 0x8f, 0x2a, 0x2b, 0x4f, 0x87, 0x3d, 0xcc, 0x8c, 0x96, 0x99, 0x2d, 0xa5, 0x43, 0xc9, 0x14,
			0x25, 0x45, 0xc5, 0x71, 0x84, 0xf3, 0xaa, 0x89, 0x23, 0x66, 0x3a, 0x01, 0x37, 0x7c, 0x58, 0x81,
			0x13, 0xb9, 0x05, 0xce, 0x63, 0x0d, 0x0b, 0xff, 0xb6, 0x95, 0x1c, 0xd8, 0xc4, 0x07, 0x16, 0xcf,
		},
		{
			0x00, 0xd7, 0xe3, 0xb8, 0xc2, 0x1e, 0x30, 0xe4, 0xbc, 0x25, 0xe6, 0xe5, 0x19, 0x05, 0x85, 0x52,
			0x40, 0x1d, 0x3d, 0x72, 0xe8, 0x71, 0x6f, 0x65, 0x93, 0xf7, 0x0a, 0xf8, 0xb6, 0x92, 0xc7, 0x24,
			0xfa, 0x9a, 0x49, 0x1a, 0xa7, 0x5a, 0x67, 0x39, 0xbb, 0x96, 0xc4, 0xf2, 0x57, 0x9f, 0x0e, 0xf3,
			0x2b, 0xd6, 0x4c, 0x0b, 0x15, 0x54, 0x07, 0x9b, 0xaf, 0xfb, 0x55, 0xbd, 0x23, 0xbe, 0xb0, 0xea,
			0x61, 0x99, 0xb2, 0x16, 0x8e, 0x70, 0xae, 0xa9, 0x83, 0xcf, 0x5b, 0x12, 0xe7, 0x5e, 0x4f, 0x11,
			0xec, 0xc0, 0xc5, 0x78, 0x1f, 0x7b, 0x8a, 0x29, 0x84, 0xb3, 0x02, 0xbf, 0xc6, 0x62, 0x7f, 0x48,
			0xfe, 0x8f, 0x0d, 0x77, 0xa1, 0x2d, 0x34, 0xcb, 0x4a, 0x0f, 0x7d, 0x3e, 0xf6, 0xf4, 0x2f, 0xfc,
			0x4e, 0x94, 0x8c, 0xb4, 0x69, 0x82, 0x9d, 0x53, 0x6e, 0xd0, 0x18, 0x81, 0xd8, 0x2e, 0x98, 0xc3,
			0x32, 0x97, 0xad, 0xa2, 0x91, 0xef, 0xdc, 0x88, 0x59, 0x79, 0xaa, 0x37, 0x03, 0x5f, 0x90, 0x14,
			0x9e, 0x7e, 0x31, 0x22, 0x9c, 0x4b, 0xd1, 0x1c, 0xff, 0x2c, 0xa4, 0xde, 0x6a, 0xe0, 0x09, 0xf9,
			0x7a, 0x6c, 0xf5, 0x17, 0x63, 0x50, 0x08, 0x8d, 0xed, 0xd9, 0xc8, 0x95, 0x60, 0x01, 0xdb, 0xac,
			0x42, 0x89, 0xcc, 0xba, 0xa5, 0x64, 0xce, 0x43, 0xb5, 0x06, 0x36, 0xeb, 0xfd, 0x41, 0x04, 0xcd,
			0x6d, 0x3a, 0x51, 0x80, 0x44, 0x28, 0x1b, 0xdd, 0xd4, 0xf0, 0x58, 0x66, 0x87, 0xd5, 0x46, 0x74,
			0x5c, 0x10, 0x7c, 0x8b, 0xab, 0xe2, 0xa6, 0x75, 0xa8, 0x56, 0x3f, 0xdf, 0x13, 0x73, 0x0c, 0xb1,
			0x68, 0x47, 0x3b, 0x6b, 0xc9, 0x38, 0x76, 0x21, 0x45, 0xa0, 0xd3, 0x86, 0xf1, 0xa3, 0xda, 0x4d,
			0x5d, 0xd2, 0xc1, 0xb9, 0x27, 0xe1, 0xe9, 0x2a, 0x3c, 0x20, 0xb7, 0x33, 0x35, 0x26, 0xca, 0xee,
		},
		{
			0x00, 0xf1, 0xad, 0xa4, 0x1f, 0x5c, 0x82, 0xf9, 0x99, 0x0d, 0x40, 0x94, 0x67, 0x4d, 0x23, 0xb9,
			0xa0, 0x88, 0x89, 0xdf, 0x3e, 0x77, 0xed, 0xa8, 0x32, 0xbc, 0x41, 0xff, 0x6a, 0xf8, 0xec, 0x02,
			0x60, 0xdb, 0x57, 0x3c, 0x8f, 0x13, 0xd3, 0xfc, 0x9d, 0x19, 0x03, 0xb2, 0x12, 0x38, 0xd7, 0xcf,
			0x2f, 0x66, 0x46, 0x51, 0x2a, 0x56, 0x84, 0xae, 0x29, 0x0f, 0x09, 0x8b, 0xb6, 0x78, 0xc8, 0x10,
			0x5b, 0x39, 0xa5, 0x55, 0xd4, 0xdd, 0x7f, 0x65, 0x27, 0xd5, 0x0c, 0x15, 0x06, 0x71, 0x7d, 0x22,
			0x20, 0xb7, 0x47, 0xba, 0x36, 0x4f, 0xe8, 0xbf, 0xf3, 0x1c, 0x05, 0xe6, 0x30, 0x81, 0x87, 0x70,
			0xef, 0x75, 0xaf, 0xce, 0xaa, 0xab, 0x63, 0x4b, 0xdc, 0x86, 0x14, 0x5e, 0x68, 0x9f, 0x1a, 0x61,
			0x95, 0x33, 0x8d, 0xd6, 0xc4, 0x76, 0xa7, 0xfa, 0x1d, 0x72, 0xac, 0x6d, 0x91, 0x04, 0x7e, 0xc7,
			0xc5, 0x79, 0xc9, 0x16, 0x25, 0xf0, 0xd9, 0xb5, 0x80, 0xcb, 0x85, 0x42, 0x5f, 0x7a, 0x4e, 0xe5,
			0x97, 0xd0, 0x58, 0x59, 0x9b, 0x9c, 0xa9, 0x83, 0xe2, 0x7c, 0x8c, 0x50, 0xa6, 0x31, 0x43, 0x3f,
			0x28, 0x90, 0x44, 0x2d, 0xbb, 0x8a, 0x62, 0xf7, 0x37, 0x98, 0xe0, 0x21, 0x4a, 0xbe, 0x11, 0x52,
			0x53, 0xb0, 0x5a, 0xb4, 0x6e, 0x48, 0x0a, 0xcc, 0xee, 0x92, 0x7b, 0xcd, 0x2c, 0xc0, 0xca, 0x3b,
			0x69, 0x0e, 0xa3, 0xda, 0x6b, 0x26, 0xb3, 0xe3, 0x2b, 0xe7, 0x74, 0xd8, 0xea, 0x45, 0xb8, 0x24,
			0x64, 0xeb, 0xc6, 0x93, 0x5d, 0x8e, 0x1e, 0x01, 0x17, 0x73, 0xf5, 0xe1, 0x3d, 0xfd, 0x35, 0x9e,
			0x4c, 0x18, 0x1b, 0xe9, 0xd1, 0x08, 0x6c, 0xb1, 0xf2, 0xc3, 0x3a, 0x2e, 0x0b, 0x49, 0x96, 0x54,
			0x34, 0xa1, 0xde, 0xd2, 0xf4, 0x6f, 0xf6, 0xfe, 0xfb, 0xa2, 0xe4, 0xbd, 0x9a, 0x07, 0xc2, 0xc1,
		},
	}
	wrapperFInv [4][256]byte

	wrapperS1InMap = [16]int{10, 11, 8, 9, 14, 15, 12, 13, 2, 3, 0, 1, 6, 7, 4, 5}
	wrapperS1InXor = [16]byte{
		0x23, 0x0c, 0x5c, 0xca, 0x24, 0xf4, 0xb4, 0xc3, 0xff, 0x74, 0x5a, 0x32, 0x43, 0x0f, 0x42, 0x73,
	}
	wrapperS1RKs = [9][16]byte{
		{
			0xdf, 0x7c, 0x6a, 0x61, 0x51, 0xb8, 0x2b, 0x20, 0x91, 0x76, 0xb0, 0x40, 0x0c, 0x88, 0x1f, 0x37,
		},
		{
			0xdb, 0x72, 0x69, 0xff, 0xd7, 0xfa, 0x76, 0xc8, 0x1b, 0xbc, 0xf2, 0x9f, 0x4a, 0x04, 0xd9, 0xbf,
		},
		{
			0x36, 0x84, 0x1e, 0x91, 0x7c, 0x80, 0xc7, 0x2e, 0xa7, 0xf2, 0xae, 0xd1, 0x70, 0x08, 0xd8, 0x19,
		},
		{
			0xdd, 0x97, 0xab, 0x3f, 0xad, 0x9f, 0x73, 0x26, 0x06, 0xe5, 0xc2, 0xc0, 0x7a, 0x65, 0x05, 0xee,
		},
		{
			0xdd, 0x6a, 0x25, 0x55, 0xa7, 0x0f, 0x20, 0xbb, 0x7a, 0x98, 0x8b, 0x84, 0xd7, 0x07, 0xf8, 0xa2,
		},
		{
			0xc5, 0xbc, 0x94, 0x64, 0x12, 0xbb, 0x6c, 0xc6, 0x18, 0x2b, 0x3f, 0x5b, 0xbf, 0x24, 0x1f, 0xe0,
		},
		{
			0xf2, 0x7b, 0xcb, 0x92, 0x4d, 0x5f, 0xd4, 0x72, 0x88, 0xe3, 0x40, 0x16, 0x9a, 0x58, 0x2c, 0xd0,
		},
		{
			0x5d, 0xb6, 0xaf, 0x4e, 0xc7, 0xee, 0x83, 0x9e, 0x98, 0x0a, 0x3b, 0x2a, 0xd5, 0x55, 0xef, 0x58,
		},
		{
			0xb0, 0xe6, 0x2b, 0xec, 0x65, 0xb3, 0xc4, 0xb4, 0x38, 0x05, 0x6b, 0xfa, 0xff, 0xeb, 0xe8, 0x64,
		},
	}
	wrapperS2RKs = [9][16]byte{
		{
			0xfd, 0x1b, 0x96, 0x45, 0x4b, 0x0c, 0x9f, 0x15, 0xec, 0x05, 0xa6, 0x76, 0x82, 0x3c, 0x7e, 0xa4,
		},
		{
			0xb9, 0x16, 0x03, 0x72, 0x3e, 0xc7, 0x92, 0x3e, 0x21, 0xfb, 0x1f, 0x3c, 0xe3, 0x96, 0x2a, 0xbd,
		},
		{
			0x8f, 0x9c, 0x24, 0xbd, 0x49, 0xcd, 0xb2, 0x56, 0x22, 0x19, 0x10, 0x47, 0x7f, 0xd6, 0xa2, 0xb4,
		},
		{
			0x63, 0x5a, 0x7e, 0xe1, 0xb3, 0x6e, 0xa8, 0xde, 0x3d, 0x4c, 0x7d, 0x47, 0xb8, 0xd3, 0xc7, 0x8c,
		},
		{
			0x80, 0x7f, 0x13, 0x59, 0xd2, 0x90, 0x90, 0x12, 0xe2, 0x26, 0x9c, 0x5a, 0xe0, 0xa5, 0x71, 0x76,
		},
		{
			0xad, 0x16, 0x8b, 0xe9, 0xf7, 0x67, 0x46, 0x70, 0x68, 0xf0, 0x41, 0x07, 0x9c, 0xe5, 0x69, 0xbe,
		},
		{
			0x1f, 0xea, 0x8e, 0x65, 0x7a, 0x7b, 0x75, 0x7b, 0xd9, 0x38, 0xaa, 0x2b, 0x5b, 0xa2, 0x60, 0xef,
		},
		{
			0x19, 0x82, 0x10, 0xb2, 0x03, 0xcd, 0x52, 0x6e, 0x4a, 0x1e, 0xdf, 0x9b, 0x57, 0xf2, 0x7b, 0x52,
		},
		{
			0xb5, 0x25, 0xa2, 0x59, 0x36, 0x25, 0x01, 0xdc, 0xf9, 0x83, 0x3d, 0xf3, 0xb3, 0x42, 0x81, 0x03,
		},
	}
	wrapperEqRKs [9][16]byte

	wrapperS12Links = [16]wrapperLink{
		{used: []int{8}, c: 0xc4},
		{used: []int{9}, c: 0x43},
		{used: []int{10}, c: 0x36},
		{used: []int{11}, c: 0x83},
		{used: []int{0, 8, 12}, c: 0x5a},
		{used: []int{1, 9, 13}, c: 0x28},
		{used: []int{2, 10, 14}, c: 0xd5},
		{used: []int{3, 11, 15}, c: 0x9a},
		{used: []int{0, 4, 12}, c: 0x20},
		{used: []int{1, 5, 13}, c: 0xc7},
		{used: []int{2, 6, 14}, c: 0x2c},
		{used: []int{3, 7, 15}, c: 0x68},
		{used: []int{4, 8, 12}, c: 0x69},
		{used: []int{5, 9, 13}, c: 0xb8},
		{used: []int{6, 10, 14}, c: 0xd7},
		{used: []int{7, 11, 15}, c: 0xcf},
	}
	wrapperOutLinks = [16]wrapperLink{
		{used: []int{1, 5, 9}, c: 0x57},
		{used: []int{0, 4, 8}, c: 0xe7},
		{used: []int{0, 8, 12}, c: 0x2a},
		{used: []int{2, 6, 10}, c: 0x95},
		{used: []int{6, 10, 14}, c: 0xfc},
		{used: []int{3, 11, 15}, c: 0x20},
		{used: []int{3, 7, 11}, c: 0x4b},
		{used: []int{4}, c: 0x70},
		{used: []int{2, 10, 14}, c: 0xeb},
		{used: []int{4, 8, 12}, c: 0xd7},
		{used: []int{5, 9, 13}, c: 0x1b},
		{used: []int{7}, c: 0x0b},
		{used: []int{7, 11, 15}, c: 0xf1},
		{used: []int{5}, c: 0x6c},
		{used: []int{6}, c: 0xa8},
		{used: []int{1, 9, 13}, c: 0xc6},
	}
	wrapperPosToFRow = [16]int{1, 0, 0, 2, 2, 3, 3, 0, 2, 0, 1, 3, 3, 1, 2, 1}

	wrapperR0Zero = [16]byte{
		0x8d, 0xb1, 0xbf, 0xda, 0x70, 0x6c, 0xa8, 0x0b, 0x1a, 0x8a, 0x82, 0x9a, 0xbd, 0xfd, 0xd6, 0x60,
	}
	wrapperR0Deps = [16][]int{
		{2, 7, 9},
		{10, 13, 15},
		{4, 8, 14},
		{5, 11, 12},
		{7},
		{13},
		{14},
		{11},
		{1, 2, 9},
		{0, 10, 15},
		{3, 4, 8},
		{5, 6, 12},
		{1, 2, 7},
		{0, 13, 15},
		{3, 8, 14},
		{5, 6, 11},
	}
	wrapperKFinalXor = [16]byte{
		0x68, 0x79, 0x9d, 0x3e, 0xb4, 0x73, 0x2f, 0x99, 0x3c, 0x90, 0x89, 0xf7, 0xd6, 0xa1, 0x45, 0x8c,
	}

	wrapperGM2 [256]byte
	wrapperGM3 [256]byte
	wrapperGM9 [256]byte
	wrapperGMB [256]byte
	wrapperGMD [256]byte
	wrapperGME [256]byte
)

func init() {
	for x := 0; x < 256; x++ {
		b := byte(x)
		wrapperGM2[x] = aesMultiply(b, 2)
		wrapperGM3[x] = aesMultiply(b, 3)
		wrapperGM9[x] = aesMultiply(b, 9)
		wrapperGMB[x] = aesMultiply(b, 11)
		wrapperGMD[x] = aesMultiply(b, 13)
		wrapperGME[x] = aesMultiply(b, 14)
	}
	for row := 0; row < 4; row++ {
		for i, v := range wrapperFXform[row] {
			wrapperFInv[row][v] = byte(i)
		}
	}
	for r := 0; r < 9; r++ {
		wrapperEqRKs[r] = wrapperInvMixCols(wrapperS2RKs[8-r])
	}
}

func wrapperShiftRows(s [16]byte) [16]byte {
	return [16]byte{
		s[0], s[5], s[10], s[15],
		s[4], s[9], s[14], s[3],
		s[8], s[13], s[2], s[7],
		s[12], s[1], s[6], s[11],
	}
}

func wrapperInvShiftRows(s [16]byte) [16]byte {
	return [16]byte{
		s[0], s[13], s[10], s[7],
		s[4], s[1], s[14], s[11],
		s[8], s[5], s[2], s[15],
		s[12], s[9], s[6], s[3],
	}
}

func wrapperMixCols(s [16]byte) [16]byte {
	var out [16]byte
	for c := 0; c < 4; c++ {
		a0, a1, a2, a3 := s[4*c], s[4*c+1], s[4*c+2], s[4*c+3]
		out[4*c] = wrapperGM2[a0] ^ wrapperGM3[a1] ^ a2 ^ a3
		out[4*c+1] = a0 ^ wrapperGM2[a1] ^ wrapperGM3[a2] ^ a3
		out[4*c+2] = a0 ^ a1 ^ wrapperGM2[a2] ^ wrapperGM3[a3]
		out[4*c+3] = wrapperGM3[a0] ^ a1 ^ a2 ^ wrapperGM2[a3]
	}
	return out
}

func wrapperInvMixCols(s [16]byte) [16]byte {
	var out [16]byte
	for c := 0; c < 4; c++ {
		a0, a1, a2, a3 := s[4*c], s[4*c+1], s[4*c+2], s[4*c+3]
		out[4*c] = wrapperGME[a0] ^ wrapperGMB[a1] ^ wrapperGMD[a2] ^ wrapperGM9[a3]
		out[4*c+1] = wrapperGM9[a0] ^ wrapperGME[a1] ^ wrapperGMB[a2] ^ wrapperGMD[a3]
		out[4*c+2] = wrapperGMD[a0] ^ wrapperGM9[a1] ^ wrapperGME[a2] ^ wrapperGMB[a3]
		out[4*c+3] = wrapperGMB[a0] ^ wrapperGMD[a1] ^ wrapperGM9[a2] ^ wrapperGME[a3]
	}
	return out
}

func wrapperDeriveCA60(cb80_2 []byte) ([]byte, error) {
	if len(cb80_2) != 16 {
		return nil, errors.New("cb80_2 must be 16 bytes")
	}
	var s [16]byte
	for i := 0; i < 16; i++ {
		s[i] = cb80_2[wrapperS1InMap[i]] ^ wrapperS1InXor[i]
	}
	for _, rk := range wrapperS1RKs {
		for i := 0; i < 16; i++ {
			s[i] = aesSBox[s[i]]
		}
		s = wrapperMixCols(wrapperShiftRows(s))
		for i := 0; i < 16; i++ {
			s[i] ^= rk[i]
		}
	}
	for i := 0; i < 16; i++ {
		s[i] = aesSBox[s[i]]
	}
	s = wrapperShiftRows(s)

	var s2 [16]byte
	for i, link := range wrapperS12Links {
		v := link.c
		for _, u := range link.used {
			v ^= s[u]
		}
		s2[i] = v
	}
	for _, rk := range wrapperS2RKs {
		for i := 0; i < 16; i++ {
			s2[i] = aesSBox[s2[i]]
		}
		s2 = wrapperMixCols(wrapperShiftRows(s2))
		for i := 0; i < 16; i++ {
			s2[i] ^= rk[i]
		}
	}
	for i := 0; i < 16; i++ {
		s2[i] = aesSBox[s2[i]]
	}
	s2 = wrapperShiftRows(s2)

	out := make([]byte, 16)
	for p, link := range wrapperOutLinks {
		v := link.c
		for _, u := range link.used {
			v ^= s2[u]
		}
		out[p] = wrapperFInv[wrapperPosToFRow[p]][v]
	}
	return out, nil
}

func wrapperDeriveAESKey(ca60 []byte) [16]byte {
	var s [16]byte
	for i := 0; i < 16; i++ {
		v := wrapperR0Zero[i]
		ft := &wrapperFXform[i&3]
		for _, p := range wrapperR0Deps[i] {
			v ^= ft[ca60[p]]
		}
		s[i] = v
	}
	for _, rk := range wrapperEqRKs {
		for i := 0; i < 16; i++ {
			s[i] = aesInvSBox[s[i]]
		}
		s = wrapperInvMixCols(wrapperInvShiftRows(s))
		for i := 0; i < 16; i++ {
			s[i] ^= rk[i]
		}
	}
	for i := 0; i < 16; i++ {
		s[i] = aesInvSBox[s[i]]
	}
	s = wrapperInvShiftRows(s)

	var u [4][4]byte
	rows := [4]int{2, 3, 0, 1}
	for c := 0; c < 4; c++ {
		for j, r := range rows {
			u[c][j] = s[4*c+r]
		}
	}
	var w [4][4]byte
	w[0] = u[0]
	for j := 0; j < 4; j++ {
		w[1][j] = u[1][j] ^ u[2][j] ^ u[3][j]
		w[2][j] = u[0][j] ^ u[2][j] ^ u[3][j]
		w[3][j] = u[0][j] ^ u[1][j] ^ u[2][j]
	}
	var key [16]byte
	for c := 0; c < 4; c++ {
		for j := 0; j < 4; j++ {
			key[4*c+j] = w[c][j] ^ wrapperKFinalXor[4*c+j]
		}
	}
	return key
}

func wrapperXformCT(ca60, iv, ct []byte) ([]byte, error) {
	if len(ca60) != 16 || len(iv) != 16 || len(ct) == 0 || len(ct)%16 != 0 {
		return nil, errors.New("invalid ca60/iv/ct length")
	}
	key := wrapperDeriveAESKey(ca60)
	cipher, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ct))
	var dec [16]byte
	prev := iv
	for off := 0; off < len(ct); off += 16 {
		blk := ct[off : off+16]
		cipher.Decrypt(dec[:], blk)
		for j := 0; j < 16; j++ {
			out[off+j] = dec[j] ^ prev[j] ^ wrapperM1Out[j]
		}
		prev = blk
	}
	return out, nil
}

func wrapperInitState(prepared []byte, length int, a, b, c []byte, size int) []byte {
	out := make([]byte, size)
	for i := 0; i < size; i++ {
		j := i % length
		cc := j & 15
		v := int(a[cc] ^ prepared[j] ^ byte((cc*81)&0xFF) ^ b[cc+1] ^ c[cc])
		out[i] = byte((2*v + (v ^ 0x7F) + 0xFE) & 0xFF)
	}
	return out
}

func wrapperDiffuseByte(a, b, c, d byte) byte {
	a8 := a + 0x83
	b8 := b + 0x83
	c8 := c + 0x83
	d8 := d + 0x83
	return byte((int(a8^bits.RotateLeft8(b8, 3)) + int(bits.RotateLeft8(c8, 5)) - int(bits.RotateLeft8(d8, 7)) + 0x7D) & 0xFF)
}

func wrapperDiffuseState(state []byte, steps int) []byte {
	st := append([]byte(nil), state...)
	for step := 0; step < steps; step++ {
		slot := step % 319
		i1 := int(uint32(step-13) % 319)
		i2 := int(uint32(step-57) % 319)
		i3 := int(uint32(step-155) % 319)
		st[slot] = wrapperDiffuseByte(st[slot], st[i1], st[i2], st[i3])
	}
	return st
}

func wrapperFoldTables(buf16, tables []byte) []byte {
	out := append([]byte(nil), buf16...)
	n := len(out)
	for i, v := range tables {
		out[i%n] ^= v
	}
	return out
}

func wrapperFoldStatePlus83(buf16, state []byte) []byte {
	out := append([]byte(nil), buf16...)
	n := len(out)
	for i, v := range state {
		out[i%n] ^= v + 0x83
	}
	return out
}

func wrapperMutateB(state, tables []byte) ([]byte, error) {
	if len(state) != 319 || len(tables) != 128 {
		return nil, errors.New("invalid state/tables length")
	}
	var b [448]byte
	copy(b[:319], state)
	copy(b[320:448], tables)
	b0 := b
	var c [16]byte
	v0 := int64(b[((int64(320)) + ((((int64(b0[int64(40)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v1 := int64(b[((int64(384)) + ((((int64(b0[int64(52)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t0 := ((((int64(16)) ^ ((v1) & (int64(16)))) ^ ((int64(b0[int64(356)])) & (int64(16)))) ^ ((v1) & (int64(b0[int64(356)]))))
	t1 := ((((int64(123)) ^ ((int64(b0[int64(356)])) & (int64(32)))) ^ ((t0) & (int64(223)))) ^ (((int64(b0[int64(356)])) & (t0)) & (int64(32))))
	t3 := ((((v0) & (int64(117))) ^ ((int64(b0[int64(353)])) & (int64(138)))) ^ (int64(16)))
	t4 := ((((int64(91)) ^ (t1)) ^ ((t3) & (int64(164)))) ^ ((t1) & (t3)))
	t6 := (((t4) & (int64(43))) | (((t1) ^ (int64(91))) & (t3)))
	b[int64(94)] = byte((((int64(b0[int64(94)])) - (t6)) & (int64(255))))
	v3 := int64(wrapperMutateZT[((((int64(b0[int64(85)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	b[int64(64)] = byte(((((((((int64(b0[int64(64)])) + (int64(131))) & (int64(255))) ^ (int64(10))) ^ ((v3) & (int64(10)))) ^ (int64(34))) + (int64(125))) & (int64(255))))
	v5 := int64(b[((int64(320)) + ((((int64(b0[int64(157)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v6 := int64(b[((int64(320)) + ((((int64(b0[int64(104)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	w7 := int64(byte(int64(236)))
	b[int64(328)] = byte(w7)
	b[int64(175)] = byte(((((int64(b0[int64(175)])) - (int64(b0[int64(52)]))) + (int64(125))) & (int64(255))))
	v9 := int64(b[((int64(384)) + ((((int64(b0[int64(44)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(100)] = byte((((int64(b0[int64(100)])) + (int64(253))) & (int64(255))))
	v11 := int64(b[((int64(320)) + ((((int64(b0[int64(17)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(387)] = byte((((((v11) ^ (int64(16))) + ((int64(b0[int64(387)])) ^ (int64(16)))) & (int64(255))) ^ (int64(16))))
	v13 := int64(wrapperMutateZT[((((int64(b0[int64(57)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	b[int64(101)] = byte((((int64(b0[int64(101)])) - (wrapperFloorDiv(((((int64(b0[int64(416)])) & (int64(140))) ^ ((v13) & (int64(115)))) ^ (int64(113))), int64(3)))) & (int64(255))))
	v15 := int64(wrapperMutateZT[((((int64(b0[int64(217)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	t21 := (((int64(16)) ^ ((int64(b0[int64(399)])) & (int64(127)))) ^ (((int64(b0[int64(399)])) & (v15)) & (int64(201))))
	t22 := ((((int64(52)) ^ ((v15) & (int64(54)))) ^ ((t21) & (int64(203)))) ^ (((v15) & (t21)) & (int64(54))))
	b[int64(249)] = byte((((int64(b0[int64(249)])) - (((((int64(b0[int64(7)])) + (int64(131))) & (int64(255))) >> uint(int64(1))) | (t22))) & (int64(255))))
	b[int64(30)] = byte(((((((int64(b0[int64(30)])) + (int64(131))) & (int64(255))) ^ (int64(88))) + (int64(125))) & (int64(255))))
	v18 := int64(b[((int64(320)) + ((((int64(b0[int64(241)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(215)] = byte((((wrapperPow3(((((v18) & (int64(200))) ^ ((int64(b0[int64(384)])) & (int64(55)))) ^ (int64(16))))) + (int64(125))) & (int64(255))))
	t38 := ((((int64(128)) ^ ((((int64(b0[int64(21)])) + (int64(131))) & (int64(255))) & (int64(127)))) ^ ((((int64(b0[int64(109)])) + (int64(131))) & (int64(255))) & (int64(127)))) ^ ((((int64(b0[int64(21)])) + (int64(131))) & (int64(255))) & (((int64(b0[int64(109)])) + (int64(131))) & (int64(255)))))
	t39 := (((((int64(b0[int64(21)])) + (int64(131))) & (int64(255))) & (((int64(b0[int64(109)])) + (int64(131))) & (int64(255)))) | ((t38) & (int64(115))))
	v20 := int64(b[((int64(320)) + (((int64(46)) - ((wrapperPow3(t39)) + (int64(238)))) & (int64(63))))])
	b[int64(447)] = byte(v20)
	v22 := int64(b[((int64(320)) + ((((int64(b0[int64(13)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t72 := ((wrapperCond((((wrapperPow3(((int64(b0[int64(146)])) + (int64(131)))))+(int64(96)))&(int64(7))) != 0, wrapperRotl8I64(((v22)&(int64(44))), ((wrapperPow3(((int64(b0[int64(146)])) + (int64(131)))))+(int64(96)))), int64(0))) ^ (int64(16)))
	w23 := int64(byte(t72))
	b[int64(382)] = byte(w23)
	v24 := int64(b[((int64(384)) + ((((int64(b0[int64(220)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t83 := ((((int64(16)) ^ (int64(b0[int64(394)]))) ^ ((((int64(b0[int64(131)])) + (int64(131))) & (int64(255))) & (int64(239)))) ^ ((int64(b0[int64(394)])) & (((int64(b0[int64(131)])) + (int64(131))) & (int64(255)))))
	t88 := (((((int64(b0[int64(131)])) + (int64(131))) & (int64(16))) ^ ((((int64(b0[int64(131)])) + (int64(131))) & (int64(255))) & (int64(b0[int64(394)])))) | (((t83) & (int64(16))) ^ ((t83) & (int64(b0[int64(401)])))))
	w25 := int64(byte((((((int64(b0[int64(331)])) ^ (int64(16))) + (wrapperCond(((v24)&(int64(7))) != 0, wrapperRotl8I64(t88, (-((v24) & (int64(7))))), int64(0)))) & (int64(255))) ^ (int64(16)))))
	b[int64(331)] = byte(w25)
	v26 := int64(b[((int64(384)) + ((((int64(b0[int64(27)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t131 := ((wrapperCond((((wrapperPow2(((v26) ^ (int64(16)))))+(int64(96)))&(int64(7))) != 0, wrapperRotl8I64(((((int64(b0[int64(10)]))+(int64(131)))&(int64(255)))>>uint(int64(1))), (-((wrapperPow2(((v26) ^ (int64(16))))) + (int64(96))))), int64(0))) ^ (int64(169)))
	w27 := int64(byte((((int64(b0[int64(67)])) - ((t131) ^ (int64(169)))) & (int64(255)))))
	b[int64(67)] = byte(w27)
	v28 := int64(wrapperMutateZT[((((int64(b0[int64(136)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	b[int64(195)] = byte((((((int64(b0[int64(195)])) + (int64(62))) & (int64(255))) - ((v28) & (int64(172)))) & (int64(255))))
	v30 := int64(b[((int64(320)) + ((((int64(b0[int64(182)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v31 := int64(b[((int64(320)) + ((((int64(b0[int64(196)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v32 := int64(b[((int64(384)) + ((((int64(b0[int64(127)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v33 := int64(b[((int64(384)) + ((((int64(b0[int64(21)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v34 := int64(wrapperMutateZT[((((int64(b0[int64(56)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	t135 := ((((int64(16)) ^ ((v33) & (int64(239)))) ^ ((v31) & (int64(239)))) ^ ((v33) & (v31)))
	t138 := ((((v33) ^ (int64(16))) & ((v31) ^ (int64(16)))) | (((((t135) - (((t135) << uint(int64(1))) & (int64(52)))) + (int64(26))) & (int64(73))) ^ (int64(8))))
	w35 := int64(byte((((((int64(b0[int64(424)])) ^ (int64(16))) + (((int64(16)) - (t138)) + (((v32) ^ (int64(16))) + (int64(240))))) & (int64(255))) ^ (int64(16)))))
	b[int64(424)] = byte(w35)
	v36 := int64(b[((int64(384)) + ((((int64(b0[int64(65)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(370)] = byte((((int64(16)) ^ ((((int64(b0[int64(140)])) + (int64(131))) & (int64(255))) & (int64(36)))) ^ (((((int64(b0[int64(140)])) + (int64(131))) & (int64(255))) & (v36)) & (int64(2)))))
	b[int64(151)] = byte(int64(125))
	w39 := int64(byte(wrapperFloorDiv((((((int64(b0[int64(134)])) + (int64(131))) & (int64(255))) & (int64(137))) | (int64(36))), int64(5))))
	b[int64(322)] = byte(w39)
	v40 := int64(b[((int64(320)) + ((((int64(b0[int64(39)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t150 := ((((((v40) ^ (int64(16))) + (int64(18))) & (int64(50))) ^ (int64(32))) | ((wrapperFloorDiv(((int64(b0[int64(340)])) ^ (int64(16))), int64(3))) & (int64(77))))
	b[int64(331)] = byte((((((w25) ^ (int64(16))) + (t150)) & (int64(255))) ^ (int64(16))))
	v42 := int64(wrapperMutateZT[((((int64(b0[int64(201)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	b[int64(237)] = byte(((((v42) ^ (int64(130))) + (int64(b0[int64(237)]))) & (int64(255))))
	v44 := int64(b[((int64(384)) + ((((int64(b0[int64(120)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v45 := int64(b[((int64(320)) + (((((v30) ^ (int64(16))) + (int64(13))) & (int64(255))) & (int64(63))))])
	t158 := ((((v45) >> uint(int64(1))) ^ (int64(8))) & ((w7) ^ (int64(16))))
	t159 := ((t158) | (((w7) ^ (int64(239))) & (((int64(b0[int64(208)])) + (int64(174))) & (int64(255)))))
	b[int64(336)] = byte((((((int64(b0[int64(336)])) ^ (int64(16))) + (t159)) & (int64(255))) ^ (int64(16))))
	v47 := int64(b[((int64(384)) + ((((int64(b0[int64(162)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t175 := (((int64(16)) ^ ((int64(b0[int64(324)])) & (int64(126)))) ^ (((int64(b0[int64(324)])) & (v47)) & (int64(129))))
	b[int64(395)] = byte(((((((int64(16)) ^ ((t175) & (int64(239)))) ^ ((v47) & (int64(126)))) ^ (((t175) & (v47)) & (int64(126)))) >> uint(int64(1))) ^ (int64(b0[int64(395)]))))
	v49 := int64(b[((int64(320)) + ((((int64(b0[int64(65)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(357)] = byte(((((((v49) ^ (int64(16))) + (int64(49))) & (int64(255))) ^ (int64(18))) ^ (int64(b0[int64(357)]))))
	b[int64(437)] = byte(((((((int64(b0[int64(437)])) ^ (int64(16))) + (int64(125))) + ((int64(0)) - (int64(b0[int64(103)])))) & (int64(255))) ^ (int64(16))))
	v52 := int64(b[((int64(384)) + ((((int64(b0[int64(173)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(227)] = byte((((((int64(b0[int64(227)])) + (int64(224))) & (int64(255))) + ((((int64(254)) * ((v52) ^ (int64(16)))) + (int64(32))) & (int64(255)))) & (int64(255))))
	v54 := int64(b[((int64(384)) + ((wrapperFloorDiv(((v34) ^ (int64(155))), int64(3))) & (int64(63))))])
	b[int64(384)] = byte((((int64(b0[int64(384)])) ^ (v54)) ^ (int64(16))))
	b[int64(351)] = byte((((((((int64(127)) * (wrapperPow2(int64(b0[int64(26)])))) + ((int64(122)) * (int64(b0[int64(26)])))) + (int64(7))) + (((int64(b0[int64(351)])) ^ (int64(16))) + (int64(240)))) & (int64(255))) ^ (int64(16))))
	v57 := int64(b[((int64(320)) + ((((int64(b0[int64(136)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t208 := ((((int64(16)) ^ ((v57) & (int64(239)))) ^ ((int64(b0[int64(386)])) & (int64(239)))) ^ ((v57) & (int64(b0[int64(386)]))))
	t210 := (((((int64(16)) ^ ((v57) & (int64(16)))) ^ ((int64(b0[int64(386)])) & (int64(16)))) ^ ((v57) & (int64(b0[int64(386)])))) | (((t208) & (int64(16))) ^ ((t208) & (int64(b0[int64(379)])))))
	b[int64(359)] = byte(((((((int64(b0[int64(375)])) >> uint(int64(1))) ^ (int64(8))) & (t210)) | (((((int64(b0[int64(375)])) >> uint(int64(1))) & (int64(61))) ^ (int64(8))) | ((t210) & (int64(189))))) ^ (int64(16))))
	t233 := ((((((int64(b0[int64(92)])) + (int64(131))) & (int64(255))) & (int64(239))) ^ ((int64(b0[int64(423)])) & (int64(138)))) ^ ((((int64(b0[int64(92)])) + (int64(131))) & (int64(255))) & (int64(b0[int64(423)]))))
	t241 := ((wrapperFloorDiv((((int64(b0[int64(155)])) + (int64(131))) & (int64(255))), int64(5))) & (int64(7)))
	t251 := ((wrapperCond((t241) != 0, wrapperRotl8I64(t233, t241), int64(0))) ^ (int64(123)))
	t254 := ((((((t251) << uint(int64(1))) & (int64(254))) ^ (int64(246))) + ((t251) ^ (int64(132)))) & (int64(255)))
	b[int64(396)] = byte(((((t254) - ((int64(b0[int64(396)])) ^ (int64(16)))) & (int64(255))) ^ (int64(239))))
	b[int64(346)] = byte(((int64(b0[int64(346)])) ^ (int64(253))))
	b[int64(344)] = byte((((((((int64(b0[int64(344)])) ^ (int64(16))) + (int64(191))) + (((int64(83)) * (wrapperPow2(((int64(b0[int64(367)])) ^ (int64(16)))))) + ((int64(128)) * ((int64(b0[int64(367)])) ^ (int64(16)))))) + (int64(65))) & (int64(255))) ^ (int64(16))))
	v62 := int64(b[((int64(320)) + ((((int64(b0[int64(116)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v63 := int64(b[((int64(384)) + ((((int64(b0[int64(85)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(96)] = byte(((((int64(254)) * ((v63) ^ (int64(16)))) + (int64(124))) & (int64(255))))
	v65 := int64(b[((int64(320)) + (((((((int64(b0[int64(39)])) + (int64(131))) & (int64(102))) + (((((((int64(b0[int64(39)])) + (int64(131))) & (int64(255))) >> uint(int64(1))) & (int64(51))) ^ (int64(34))) ^ (int64(93)))) + (int64(7))) & (int64(63))) ^ (int64(32))))])
	v66 := int64(wrapperMutateZT[((((int64(b0[int64(33)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	b[int64(374)] = byte((((((int64(16)) ^ ((v65) & (int64(125)))) ^ ((v66) & (int64(16)))) ^ ((v65) & (v66))) ^ (int64(b0[int64(374)]))))
	v68 := int64(b[((int64(384)) + ((((int64(b0[int64(105)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v69 := int64(b[((int64(384)) + ((((int64(b0[int64(239)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	v70 := int64(wrapperMutateZT[((((int64(b0[int64(239)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	t294 := (((((int64(b0[int64(355)])) & (int64(16))) ^ ((int64(b0[int64(340)])) & (int64(111)))) ^ ((int64(b0[int64(355)])) & (int64(b0[int64(340)])))) | ((((int64(b0[int64(221)])) + (int64(131))) & (int64(255))) & ((int64(b0[int64(355)])) ^ (int64(16)))))
	b[int64(442)] = byte(((((((int64(b0[int64(142)])) + (int64(131))) & (int64(255))) & (int64(128))) ^ (int64(16))) ^ ((t294) & (int64(127)))))
	v72 := int64(b[((int64(320)) + ((((int64(b0[int64(171)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	b[int64(44)] = byte(((((((((int64(b0[int64(44)])) + (int64(131))) & (int64(255))) ^ (int64(247))) ^ ((((((wrapperFloorDiv(((v72) ^ (int64(16))), int64(5))) + (int64(205))) + (int64(b0[int64(24)]))) + (int64(54))) & (int64(255))) ^ (int64(54)))) ^ (int64(65))) + (int64(125))) & (int64(255))))
	b[int64(424)] = byte(((((((((int64(b0[int64(330)])) & (int64(32))) | (((((int64(b0[int64(137)])) + (int64(131))) & (int64(255))) >> uint(int64(1))) & (int64(95)))) - (((int64(b0[int64(137)])) + (int64(131))) & (int64(182)))) + (int64(91))) & (int64(255))) ^ (w35)) ^ (int64(91))))
	b[int64(345)] = byte(((((int64(3)) * ((((w27) + (int64(131))) & (int64(79))) ^ (int64(32)))) & (int64(255))) ^ (int64(b0[int64(345)]))))
	b[int64(371)] = byte(int64(165))
	b[int64(420)] = byte(((int64(b0[int64(420)])) ^ (int64(189))))
	v78 := int64(b[((int64(320)) + ((((int64(b0[int64(37)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t319 := (((((((int64(b0[int64(401)])) & (int64(161))) ^ ((v78) & (int64(94)))) ^ (int64(30))) + (int64(b0[int64(188)]))) + (int64(131))) & (int64(255)))
	w79 := int64(byte((((t319) + (int64(125))) & (int64(255)))))
	b[int64(188)] = byte(w79)
	v80 := int64(wrapperMutateZT[((((int64(b0[int64(193)])) + (int64(131))) & (int64(255))) & (int64(63)))])
	t323 := (((int64(b0[int64(404)])) ^ (int64(16))) & (((v80) ^ (int64(125))) | (((int64(b0[int64(61)])) + (int64(131))) & (int64(255)))))
	t325 := ((t323) | (((v80) ^ (int64(125))) & (((int64(b0[int64(61)])) + (int64(131))) & (int64(255)))))
	b[int64(358)] = byte((((((int64(b0[int64(358)])) ^ (int64(16))) - (t325)) & (int64(255))) ^ (int64(16))))
	v82 := int64(b[((int64(320)) + ((((int64(b0[int64(159)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t329 := ((((int64(16)) ^ (v69)) ^ ((((int64(b0[int64(148)])) + (int64(131))) & (int64(255))) & (int64(239)))) ^ ((v69) & (((int64(b0[int64(148)])) + (int64(131))) & (int64(255)))))
	b[int64(372)] = byte((((((((int64(16)) ^ ((v82) & (int64(23)))) ^ ((t329) & (int64(2)))) ^ (((v82) & (t329)) & (int64(6)))) & (int64(223))) ^ (int64(b0[int64(372)]))) ^ (int64(32))))
	t345 := ((((int64(16)) ^ (int64(b0[int64(417)]))) ^ ((((int64(b0[int64(116)])) + (int64(131))) & (int64(255))) & (int64(239)))) ^ ((int64(b0[int64(417)])) & (((int64(b0[int64(116)])) + (int64(131))) & (int64(255)))))
	t347 := ((((t345) & (int64(16))) ^ ((t345) & (int64(b0[int64(350)])))) | (((int64(b0[int64(417)])) ^ (int64(16))) & (((int64(b0[int64(116)])) + (int64(131))) & (int64(255)))))
	t353 := (((((((int64(b0[int64(39)])) + (int64(131))) & (int64(102))) + ((((((int64(b0[int64(39)])) + (int64(131))) & (int64(255))) >> uint(int64(1))) & (int64(51))) ^ (int64(127)))) + (int64(231))) & (int64(255))) >> uint(int64(1)))
	t368 := (((t347) & ((w39) ^ (int64(16)))) | (((w39) ^ (int64(16))) & (t353)))
	t371 := (((t347) & (t353)) | (t368))
	b[int64(348)] = byte(((t371) ^ (int64(16))))
	v85 := int64(b[((int64(384)) + ((((w79) + (int64(131))) & (int64(255))) & (int64(63))))])
	v86 := int64(b[((int64(384)) + ((((int64(b0[int64(41)])) + (int64(131))) & (int64(255))) & (int64(63))))])
	t383 := ((((int64(16)) ^ (v86)) ^ ((((int64(b0[int64(247)])) + (int64(131))) & (int64(255))) & (int64(239)))) ^ ((v86) & (((int64(b0[int64(247)])) + (int64(131))) & (int64(255)))))
	t394 := (((((int64(b0[int64(247)])) + (int64(131))) & (int64(16))) ^ ((((int64(b0[int64(247)])) + (int64(131))) & (int64(255))) & (v86))) | (((t383) & (int64(16))) ^ ((t383) & (int64(b0[int64(416)])))))
	t409 := wrapperCond((((int64(b0[int64(4)]))+(int64(131)))&(int64(7))) != 0, wrapperRotl8I64(((int64(b0[int64(431)]))^(int64(16))), ((int64(b0[int64(4)]))+(int64(131)))), int64(0))
	t418 := ((t394) & (t409))
	t425 := (((w23) ^ (int64(16))) & (t409))
	t431 := (((t394) & ((w23) ^ (int64(16)))) | (t425))
	t439 := (((((int64(b0[int64(355)])) ^ (int64(16))) + (int64(127))) + ((t418) | (t431))) & (int64(255)))
	b[int64(355)] = byte(((((t439) + (int64(1))) & (int64(255))) ^ (int64(144))))
	b[int64(340)] = byte((((wrapperPow2(((((int64(b0[int64(443)])) & (int64(51))) ^ ((int64(b0[int64(373)])) & (int64(239)))) ^ ((int64(b0[int64(443)])) & (int64(b0[int64(373)])))))) & (int64(255))) ^ (int64(16))))
	t461 := (((((int64(b0[int64(362)])) ^ (int64(16))) + (int64(118))) + ((((int64(b0[int64(323)])) ^ (int64(16))) + (int64(246))) - ((int64(b0[int64(445)])) & (int64(37))))) & (int64(255)))
	b[int64(362)] = byte(((((t461) + (int64(10))) & (int64(255))) ^ (int64(144))))
	c[int64(0)] = byte(int64(220))
	c[int64(1)] = byte(int64(21))
	c[int64(2)] = byte(int64(131))
	w93 := int64(byte(int64(105)))
	c[int64(3)] = byte(w93)
	c[int64(4)] = byte(int64(27))
	c[int64(5)] = byte(int64(42))
	w96 := int64(byte(int64(213)))
	c[int64(6)] = byte(w96)
	c[int64(7)] = byte(int64(211))
	w98 := int64(byte(int64(223)))
	c[int64(8)] = byte(w98)
	c[int64(9)] = byte(int64(178))
	w100 := int64(byte(int64(251)))
	c[int64(10)] = byte(w100)
	c[int64(11)] = byte(int64(218))
	w102 := int64(byte(int64(3)))
	c[int64(12)] = byte(w102)
	w103 := int64(byte(int64(172)))
	c[int64(13)] = byte(w103)
	c[int64(14)] = byte(int64(161))
	c[int64(15)] = byte(int64(18))
	w106 := int64(byte(int64(83)))
	c[int64(0)] = byte(w106)
	c[int64(1)] = byte(int64(9))
	w108 := int64(byte(int64(28)))
	c[int64(2)] = byte(w108)
	w109 := int64(byte((((((((((int64(b0[int64(39)])) + (int64(131))) & (int64(102))) + (((((((int64(b0[int64(39)])) + (int64(131))) & (int64(255))) >> uint(int64(1))) & (int64(51))) ^ (int64(34))) ^ (int64(93)))) + (int64(214))) + (((w93) ^ (int64(113))) + (int64(143)))) + (int64(2))) & (int64(255))) ^ (int64(241)))))
	c[int64(3)] = byte(w109)
	w110 := int64(byte(int64(22)))
	c[int64(4)] = byte(w110)
	c[int64(5)] = byte(int64(27))
	w112 := int64(byte((((((wrapperFloorDiv(((v9) ^ (int64(16))), int64(5))) ^ (int64(112))) + (((((w96) ^ (int64(230))) ^ (int64(205))) ^ (int64(200))) ^ (int64(46)))) & (int64(255))) ^ (int64(205)))))
	c[int64(6)] = byte(w112)
	w113 := int64(byte(int64(140)))
	c[int64(7)] = byte(w113)
	t490 := ((((((((int64(b0[int64(69)])) + (int64(131))) & (int64(85))) ^ (int64(34))) * ((v62) ^ (int64(239)))) + ((w98) ^ (int64(199)))) + (int64(97))) & (int64(255)))
	w114 := int64(byte(((t490) ^ (int64(199)))))
	c[int64(8)] = byte(w114)
	c[int64(9)] = byte(int64(8))
	w116 := int64(byte((((((((w100) ^ (int64(99))) + (int64(205))) + (((int64(127)) * (wrapperPow3(t39))) + ((int64(128)) * (t39)))) + (int64(51))) & (int64(255))) ^ (int64(99)))))
	c[int64(10)] = byte(w116)
	c[int64(11)] = byte(int64(46))
	t505 := (((int64(b0[int64(393)])) ^ (int64(16))) & (((v44) ^ (int64(16))) | ((int64(b0[int64(401)])) ^ (int64(16)))))
	t506 := (((((int64(16)) ^ ((v44) & (int64(16)))) ^ ((int64(b0[int64(401)])) & (int64(16)))) ^ ((v44) & (int64(b0[int64(401)])))) | (t505))
	w118 := int64(byte(((((((int64(233)) - ((((t506) & (int64(95))) ^ ((int64(b0[int64(437)])) & (int64(79)))) ^ ((t506) & (int64(b0[int64(437)]))))) + (((w102) ^ (int64(27))) + (int64(229)))) + (int64(18))) & (int64(255))) ^ (int64(155)))))
	c[int64(12)] = byte(w118)
	w119 := int64(byte((((((((v70) ^ (int64(125))) + (int64(1))) + (((w103) ^ (int64(52))) + (int64(204)))) + (int64(51))) & (int64(255))) ^ (int64(52)))))
	c[int64(13)] = byte(w119)
	c[int64(14)] = byte(int64(251))
	w121 := int64(byte(int64(199)))
	c[int64(15)] = byte(w121)
	t558 := (((int64(b0[int64(402)])) ^ (int64(16))) & ((wrapperCond(((int64(b0[int64(323)]))&(int64(7))) != 0, wrapperRotl8I64(int64(55), int64(b0[int64(323)])), int64(0))) | (int64(45))))
	t562 := ((t558) | ((wrapperCond(((int64(b0[int64(323)]))&(int64(7))) != 0, wrapperRotl8I64(int64(55), int64(b0[int64(323)])), int64(0))) & (int64(45))))
	c[int64(0)] = byte(((((((((((wrapperPow2(((v6) ^ (int64(16))))) & (int64(255))) & (((int64(b0[int64(388)])) & (int64(159))) ^ (int64(46)))) ^ (int64(75))) + (t562)) + (int64(60))) + (((w106) ^ (int64(68))) + (int64(188)))) + (int64(8))) & (int64(255))) ^ (int64(68))))
	c[int64(1)] = byte(int64(42))
	c[int64(2)] = byte((((((wrapperRotl8I64(v85, int64(6))) ^ (int64(185))) + (((w108) ^ (int64(62))) ^ (int64(165)))) & (int64(255))) ^ (int64(155))))
	c[int64(3)] = byte((((((((w109) ^ (int64(113))) + (int64(66))) + (wrapperFloorDiv(((v34) ^ (int64(155))), int64(3)))) + (int64(62))) & (int64(255))) ^ (int64(241))))
	c[int64(4)] = byte((((w110) + (int64(192))) & (int64(255))))
	c[int64(5)] = byte(int64(61))
	c[int64(6)] = byte(((((((w112) ^ (int64(77))) + (int64(116))) + (int64(45))) & (int64(255))) ^ (int64(77))))
	t585 := (((((((((v5) ^ (int64(16))) + (int64(2))) & (int64(255))) ^ (int64(56))) ^ ((((int64(b0[int64(125)])) + (int64(131))) & (int64(201))) ^ (int64(129)))) ^ (int64(158))) + (((((w113) ^ (int64(89))) ^ (int64(70))) ^ (int64(55))) ^ (int64(227)))) & (int64(255)))
	c[int64(7)] = byte(((t585) ^ (int64(203))))
	c[int64(8)] = byte(((((((w114) ^ (int64(71))) + (int64(86))) + (int64(52))) & (int64(255))) ^ (int64(71))))
	c[int64(9)] = byte(int64(143))
	c[int64(10)] = byte(((((((w116) ^ (int64(99))) + (int64(102))) + (int64(16))) & (int64(255))) ^ (int64(99))))
	c[int64(11)] = byte(int64(225))
	c[int64(12)] = byte(((((((w118) ^ (int64(27))) + (int64(201))) + (int64(42))) & (int64(255))) ^ (int64(155))))
	c[int64(13)] = byte((((((((w119) ^ (int64(52))) + (int64(196))) + (((v30) ^ (int64(16))) + (int64(240)))) + (int64(89))) & (int64(255))) ^ (int64(52))))
	c[int64(14)] = byte(int64(42))
	c[int64(15)] = byte(((((((((((v68) & (int64(32))) ^ ((t329) & (int64(198)))) ^ (int64(89))) ^ (int64(89))) + (int64(119))) + (((w121) ^ (int64(10))) + (int64(246)))) + (int64(19))) & (int64(255))) ^ (int64(138))))
	copy(state, b[:319])
	copy(tables, b[320:448])
	out := make([]byte, 16)
	copy(out, c[:])
	return out, nil
}

func wrapperXcyc(data, mask []byte) []byte {
	out := make([]byte, len(data))
	mlen := len(mask)
	for i, b := range data {
		out[i] = b ^ mask[i%mlen]
	}
	return out
}

func wrapperMixStageC(buf16 []byte) []byte {
	buf := append([]byte(nil), buf16...)
	m := wrapperMCA80[:]
	for step := 0; step < 256; step++ {
		r8 := step & 15
		i1 := (step - 7) & 15
		i2 := (step - 37) & 15
		i3 := (step - 177) & 15
		buf[r8] ^= bits.RotateLeft8(buf[i1]^m[i1], 1) ^ bits.RotateLeft8(buf[i2]^m[i2], 6) ^ bits.RotateLeft8(buf[i3]^m[i3], 5)
	}
	return buf
}

func wrapperParseRecords(plain []byte) (wrapperFields, error) {
	if len(plain) < 12 {
		return wrapperFields{}, errors.New("payload too short")
	}
	ver := binary.BigEndian.Uint32(plain[0:4])
	magic := binary.BigEndian.Uint32(plain[4:8])
	area := binary.BigEndian.Uint32(plain[8:12])
	if ver != 1 || magic != 0x30392033 || uint64(12)+uint64(area) > uint64(len(plain)) {
		return wrapperFields{}, fmt.Errorf("invalid payload header: ver=%d, magic=0x%x, area=%d", ver, magic, area)
	}
	recs := make(map[uint32][]byte)
	off := 12
	end := 12 + int(area)
	for off < end {
		if off+8 > end {
			return wrapperFields{}, errors.New("truncated record header")
		}
		tag := binary.BigEndian.Uint32(plain[off : off+4])
		ln := binary.BigEndian.Uint32(plain[off+4 : off+8])
		off += 8
		if uint64(off)+uint64(ln) > uint64(end) {
			return wrapperFields{}, fmt.Errorf("truncated record body for tag 0x%x", tag)
		}
		val := make([]byte, int(ln))
		copy(val, plain[off:off+int(ln)])
		recs[tag] = val
		off += int(ln)
	}
	f1Raw, ok := recs[0x34203837]
	if !ok || len(f1Raw) != 8 {
		return wrapperFields{}, errors.New("missing or invalid f1 record")
	}
	f2, ok2 := recs[0x20356520]
	f3, ok3 := recs[0x63332035]
	f4, ok4 := recs[0x320A3030]
	f5, ok5 := recs[0x8F72B01C]
	if !ok2 || !ok3 || !ok4 || !ok5 {
		return wrapperFields{}, errors.New("missing required container TLV record")
	}
	return wrapperFields{
		f1: binary.BigEndian.Uint64(f1Raw),
		f2: f2,
		f3: f3,
		f4: f4,
		f5: f5,
	}, nil
}

func wrapperRunFlow(sampleBytes []byte, aid string) (wrapperFields, error) {
	if len(sampleBytes) < 8+16+16+20 {
		return wrapperFields{}, errors.New("sample packet too short")
	}
	ver := binary.BigEndian.Uint32(sampleBytes[0:4])
	plenU := binary.BigEndian.Uint32(sampleBytes[4:8])
	if ver != 1 || uint64(8)+uint64(plenU)+16+20 >= uint64(len(sampleBytes)) {
		return wrapperFields{}, fmt.Errorf("invalid packet header: ver=%d, prefix_len=%d", ver, plenU)
	}
	plen := int(plenU)
	if 18+plen > len(wrapperTPre) || 26+plen > len(wrapperTPre) {
		return wrapperFields{}, fmt.Errorf("prefix length %d exceeds work buffer", plen)
	}
	prefix := sampleBytes[8 : 8+plen]
	iv := sampleBytes[8+plen : 8+plen+16]
	ct := sampleBytes[8+plen+16 : len(sampleBytes)-20]
	tail := sampleBytes[len(sampleBytes)-20:]
	if len(ct) == 0 || len(ct)%16 != 0 {
		return wrapperFields{}, fmt.Errorf("ciphertext length %d is not a multiple of 16", len(ct))
	}

	v, err := wrapperVFromAID(aid)
	if err != nil {
		return wrapperFields{}, err
	}

	buf := wrapperTPre
	for i := 0; i < 18; i++ {
		buf[i] ^= v[i]
	}
	for i := 0; i < plen; i++ {
		buf[18+i] ^= prefix[i]
	}
	for i := 0; i < 26; i++ {
		buf[i] ^= wrapperMask26[i]
	}
	state := wrapperInitState(buf[:], 26+plen, wrapperA2[:], wrapperB2[:], wrapperC2[:], 319)
	state = wrapperDiffuseState(state, 1276)
	tables := append([]byte(nil), wrapperTablesInit[:]...)

	beforeFT, err := wrapperMutateB(state, tables)
	if err != nil {
		return wrapperFields{}, err
	}
	ft := wrapperFoldTables(beforeFT, tables)
	folded := wrapperFoldStatePlus83(ft, state)
	mix16 := wrapperMixStageC(folded)

	copy(buf[:16], mix16)
	md5_1 := md5.Sum(wrapperXcyc(buf[:255], wrapperMCA80[:]))
	cb80_2 := wrapperXcyc(wrapperXcyc(md5_1[:], wrapperMCA80[:]), wrapperM5FCF0[:])
	cb80_3 := wrapperXcyc(cb80_2, wrapperM5FFD8[:])

	ca50In := make([]byte, 0, 48)
	ca50In = append(ca50In, wrapperP1[:]...)
	ca50In = append(ca50In, wrapperXcyc(cb80_3, wrapperMCA80[:])...)
	ca50In = append(ca50In, wrapperP2[:]...)
	ca50 := md5.Sum(ca50In)

	s1 := sha1.Sum(sampleBytes[4 : len(sampleBytes)-20])
	encHead, err := aesBlockEncrypt(ca50[:], s1[:16])
	if err != nil {
		return wrapperFields{}, err
	}
	var expectedTail [20]byte
	copy(expectedTail[:16], encHead)
	copy(expectedTail[16:20], s1[16:20])
	if !bytes.Equal(expectedTail[:], tail) {
		return wrapperFields{}, errors.New("tail verification failed")
	}

	ca60, err := wrapperDeriveCA60(cb80_2)
	if err != nil {
		return wrapperFields{}, err
	}
	rawBuf, err := wrapperXformCT(ca60, iv, ct)
	if err != nil {
		return wrapperFields{}, err
	}
	plain := wrapperXcyc(rawBuf, wrapperM1Out[:])
	return wrapperParseRecords(plain)
}
