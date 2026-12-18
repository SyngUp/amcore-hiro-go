# Spatial audio data and attribution

The Huffman trees and QMF prototype in [tables.go](tables.go) come from
the [ETSI TS 103 420 V1.2.1 companion tables](https://www.etsi.org/deliver/etsi_ts/103400_103499/103420/01.02.01_60/ts_103420v010201p0.zip).
The Go decoder implements the published syntax and equations.

The low-band surround correction in [qmf.go](qmf.go) adapts the
[21-tap phase coefficients from joc-core](https://github.com/itouakirai/am-hook/blob/a381aad22165c3a7573315e318344af2c34d6bba/crates/joc-core/src/joc_dec/tables.rs).
The coefficient pairs have been combined and scaled for this implementation.

MIT License

Copyright (c) 2026 TheM14

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

## Headphone impulse responses

Copyright 2018, University of York. The SADIE II subject datasets (`D1`
Neumann KU100, `D2` KEMAR, and human subjects `H3`–`H20`) are licensed under
the [Apache License, Version 2.0](hrir/LICENSE).
See the [SADIE II database](https://www.york.ac.uk/sadie-project/database.html)
and [measurement paper](https://doi.org/10.3390/app8112029).

[hrir/d1.f32](hrir/d1.f32), [hrir/d2.f32](hrir/d2.f32), and
`hrir/h3.f32`–`hrir/h20.f32` are modified subsets of the corresponding
`*_48K_24bit_256tap_FIR_SOFA.sofa` files published at
<https://sofacoustics.org/data/database/sadie/>.
Only eleven exact measured directions are retained per subject, in WAVE
7.1.4 speaker order excluding LFE. The two 256-sample responses per direction
were converted to little-endian float32 without resampling.
[hrir/extract.py](hrir/extract.py) verifies every source SHA-256 digest and
reproduces the files. No SOFA parser is linked into the player.
