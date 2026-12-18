"""Extract the fixed 7.1.4 virtual speakers from SADIE II subjects (D1, D2, H3-H20).

Usage:
  python extract.py D2_48K_24bit_256tap_FIR_SOFA.sofa [more.sofa ...]

Requires h5py and NumPy for regeneration only. See ../NOTICE.md.
"""
import hashlib
from pathlib import Path
import sys

import h5py
import numpy as np

DIGESTS = {
    "D1": "e6c72a84dd947b5ef75438ab96a9c2a32ed10f033472b9c4c11a49aff00a8a31",
    "D2": "bb5980288fc5c990c821e02c5ddfa274759079b723973cd6ca47ac577243aa0c",
    "H3": "e0ca2a7d3a345b6d5e4513f09fc4b71bebe2235aff93f7b27a716a0d5a3772fd",
    "H4": "a9b8607a52979d4537d1ee40832375a8e4176a21de8d3860629514df72901199",
    "H5": "2260d70fc883158cf29500f692ada416411c9dabb4c61088333b86a38e77a1c0",
    "H6": "963803dd012e15e5bdf733c6613c2b67f338693f81d03a374b4de1b3c438c737",
    "H7": "3ad5537e37fb0d4cc35fd370a69ff7d8aa2d0118f2baf176b017ec7994d2d493",
    "H8": "8ecb8ec98088bd6528b5b8eb24d7a8b363626a396361a75edbd2c038e98cf776",
    "H9": "d45464d7c40606437b84fe64e93b4bd8ab387c38fdd00016ec5b658b2c6199f1",
    "H10": "5d1d610395d142a6a10b36cc8f593b11f27566611f8d0d50022ef21dfb181099",
    "H11": "301eae4f50451f3f2f141a1e336d6e8741d60259b9681b734271b645166cc6ba",
    "H12": "44306dad84af6976597ec0ed1d7dbbbc13e0696a41515a9a00ce39bfb6202bd0",
    "H13": "993c7a9b56e7925c7af9bf041203a7d339d3ebbe2a4a2de48d4a9fcbe3394785",
    "H14": "bda58e01012f9127dd1cef1636bf339eb61e5f2ca1ce5f122a64777e0a66a64b",
    "H15": "c9749c11467925df9ac63f3f540c233aaa8da6f17398a8776977afa822e6a69e",
    "H16": "f5d0d8083eded813f05c084d03dfc830a2c00b4b69a14ee884163053eb177d6e",
    "H17": "e6f8257327dc2bde1da84c7f2fdcaca3562f68cfd209aa34e60f5c9cf98efc49",
    "H18": "d6c75365ac59ce806f880fbea9fd73705386db60fff6e1ca7c6b25bd4cb0bbe1",
    "H19": "a7120b4b648695100cb9892cd062320db8bf5abc672408603a37b74f1596c08d",
    "H20": "6955286fdd294b1b2707f86aef5c29857125e74607bc3c835ec5f359c6dde423",
}

# SOFA positive azimuth points left. Data.IR stores the left ear first.
DIRECTIONS = [
    (30, 0), (-30, 0), (0, 0), (135, 0), (-135, 0), (90, 0), (-90, 0),
    (45, 45), (-45, 45), (135, 45), (-135, 45),
]

for arg in sys.argv[1:]:
    source = Path(arg)
    subject = source.name.split("_", 1)[0].upper()
    if subject not in DIGESTS:
        raise ValueError(f"unknown SADIE II subject {subject!r}")
    if hashlib.sha256(source.read_bytes()).hexdigest() != DIGESTS[subject]:
        raise ValueError(f"unexpected SOFA source digest for {subject}")
    with h5py.File(source) as f:
        assert f["Data.SamplingRate"][0] == 48000 and not f["Data.Delay"][:].any()
        p = f["SourcePosition"][:]
        irs = []
        for azimuth, elevation in DIRECTIONS:
            row, = np.flatnonzero((p[:, 0] == azimuth % 360) & (p[:, 1] == elevation))
            irs.append(f["Data.IR"][row])
        result = np.asarray(irs, dtype="<f4")
        assert result.shape == (11, 2, 256)
        result.tofile(Path(__file__).with_name(f"{subject.lower()}.f32"))
