#!/usr/bin/env python3
"""The update payload's bundle: the release archive without macOS ._ metadata
entries and without trust/ (a node keeps its own trust roots), every entry owned
by root and a symlink's mode 0777, as the 1.2.15 payload was. Every other entry
keeps its bytes, mode and times.

    clean-update-payload.py <release archive .tar.gz> <out .tar.gz>
"""
import os
import sys
import tarfile

src, out = sys.argv[1], sys.argv[2]
kept = dropped = 0
with tarfile.open(src, 'r:gz') as tin, tarfile.open(out, 'w:gz', format=tin.format) as tout:
    for member in tin:
        parts = member.name.split('/')
        if os.path.basename(member.name).startswith('._') or (len(parts) >= 2 and parts[1] == 'trust'):
            dropped += 1
            continue
        member.uid = member.gid = 0
        member.uname = member.gname = ''
        if member.issym():
            member.mode = 0o777
        tout.addfile(member, tin.extractfile(member) if member.isfile() else None)
        kept += 1
print(f'{out}: kept {kept} entries, dropped {dropped}')
