#!/usr/bin/env python3
"""Moves an Authenticode signature between copies of the same Windows program.

  winsig.py extract SIGNED.exe SIGNATURE   write the signature a signed program carries
  winsig.py attach PROGRAM.exe SIGNATURE   add it to an unsigned program, in place

The CLI's builds are reproducible, so a program built and signed on one machine
and the one the release workflow builds are the same file. Only the signature
travels, and attach refuses one made for a different program: it must be a
certificate table of its own length whose signed SHA-256 is the program's. Who
signed it is Windows' to check (signtool verify /pa, which sign-cli runs).

Standard library only.
"""

import hashlib
import struct
import sys


def fail(message):
    sys.exit(f"winsig: {message}")


def layout(data):
    """The offsets of the PE checksum and of the certificate table's entry."""
    if data[:2] != b"MZ":
        fail("not a Windows program")
    pe = struct.unpack_from("<I", data, 0x3C)[0]
    if data[pe : pe + 4] != b"PE\0\0":
        fail("not a Windows program")
    optional = pe + 24
    magic = struct.unpack_from("<H", data, optional)[0]
    if magic != 0x20B:
        fail("not a 64-bit Windows program")
    return optional + 64, optional + 112 + 4 * 8


def checksum(data, at):
    """The PE checksum of data, whose checksum field is at the offset at."""
    blank = bytes(data[:at]) + bytes(4) + bytes(data[at + 4 :])
    blank += bytes(len(blank) % 2)
    total = sum(struct.unpack(f"<{len(blank) // 2}H", blank))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return total + len(data)


# A SHA-256 DigestInfo without its 32 bytes, as Authenticode's signed content
# holds the program's hash.
DIGEST_INFO = bytes.fromhex("3031300d060960864801650304020105000420")


def signs(signature, digest):
    """Whether signature is one PKCS #7 entry that names digest."""
    if len(signature) < 16 or len(signature) % 8:
        return False
    length, revision, kind = struct.unpack_from("<IHH", signature)
    padded = length + -length % 8
    return (
        (padded, revision, kind) == (len(signature), 0x200, 2)
        and signature[8] == 0x30
        and DIGEST_INFO + digest in signature[8:length]
    )


def extract(signed_path, signature_path):
    with open(signed_path, "rb") as f:
        data = f.read()
    _, entry = layout(data)
    start, size = struct.unpack_from("<II", data, entry)
    if not size:
        fail(f"{signed_path} isn't signed")
    if start + size != len(data):
        fail(f"{signed_path} has data after its signature")
    with open(signature_path, "wb") as f:
        f.write(data[start:])


def attach(program_path, signature_path):
    with open(program_path, "rb") as f:
        data = bytearray(f.read())
    with open(signature_path, "rb") as f:
        signature = f.read()
    check, entry = layout(data)
    if struct.unpack_from("<II", data, entry) != (0, 0):
        fail(f"{program_path} is already signed")
    data += bytes(-len(data) % 8)
    # What Authenticode signs: the file without its checksum and this entry.
    digest = hashlib.sha256(data[:check] + data[check + 4 : entry] + data[entry + 8 :]).digest()
    if not signs(signature, digest):
        fail(f"{signature_path} isn't a signature of this build of {program_path}")
    struct.pack_into("<II", data, entry, len(data), len(signature))
    data += signature
    struct.pack_into("<I", data, check, checksum(data, check))
    with open(program_path, "wb") as f:
        f.write(data)


if __name__ == "__main__":
    commands = {"extract": extract, "attach": attach}
    if len(sys.argv) != 4 or sys.argv[1] not in commands:
        sys.exit(__doc__)
    commands[sys.argv[1]](sys.argv[2], sys.argv[3])
