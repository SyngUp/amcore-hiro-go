"""Extract the fixed 7.1.4 virtual speakers from SADIE II D2. Run manually.

Usage: python extract.py D2_48K_24bit_256tap_FIR_SOFA.sofa
Requires h5py and NumPy for regeneration only. See ../NOTICE.md.
"""
import hashlib
from pathlib import Path
import sys

import h5py
import numpy as np

source = Path(sys.argv[1])
digest = "bb5980288fc5c990c821e02c5ddfa274759079b723973cd6ca47ac577243aa0c"
if hashlib.sha256(source.read_bytes()).hexdigest() != digest:
    raise ValueError("unexpected SOFA source")
# SOFA positive azimuth points left. Data.IR stores the left ear first.
directions = [(30, 0), (-30, 0), (0, 0), (135, 0), (-135, 0), (90, 0), (-90, 0),
              (45, 45), (-45, 45), (135, 45), (-135, 45)]
with h5py.File(source) as f:
    assert f["Data.SamplingRate"][0] == 48000 and not f["Data.Delay"][:].any()
    p = f["SourcePosition"][:]
    irs = []
    for azimuth, elevation in directions:
        row, = np.flatnonzero((p[:, 0] == azimuth % 360) & (p[:, 1] == elevation))
        irs.append(f["Data.IR"][row])
    result = np.asarray(irs, dtype="<f4")
    assert result.shape == (11, 2, 256)
    result.tofile(Path(__file__).with_name("d2.f32"))
