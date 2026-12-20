---
title: "elfpatch"
weight: 20
---

# elfpatch {#elfpatch}

`github.com/go-binfmt/elfpatch` is a pure-Go replacement for the subset of
[NixOS patchelf](https://github.com/NixOS/patchelf) that package builders use:
read and edit the **interpreter**, **RPATH/RUNPATH**, **DT_SONAME** and
**DT_NEEDED** of ELF files, growing the file when a value does not fit. It is a
library and a command.

```sh
go install github.com/go-binfmt/elfpatch/cmd/elfpatch@latest

elfpatch --print-rpath bin/tool
elfpatch --set-rpath '$ORIGIN/../lib' bin/tool
elfpatch --set-interpreter /lib/ld-musl-x86_64.so.1 bin/tool
elfpatch --remove-needed libm.so.6 --shrink-rpath bin/tool
elfpatch --add-needed libextra.so.1 --add-rpath '$ORIGIN/../lib' bin/tool
elfpatch --set-soname libfoo.so.2 lib/libfoo.so.1
elfpatch --dry-run --set-rpath '$ORIGIN/lib' bin/tool     # prints the change, writes nothing
```

The library is `github.com/go-binfmt/elfpatch`: `Open`, `Parse`, `Patch`, and the
`File` methods `Interpreter`, `Needed`, `Soname`, `Rpath`, `Runpath`,
`SetInterpreter`, `SetRpath`, `AddRpath`, `RemoveRpath`, `RemoveNeeded`,
`ReplaceNeeded`, `AddNeeded`, `SetSoname` and `ShrinkRpath`. Since v0.6.0,
`ShrinkRpath` takes the list of allowed prefixes (`nil` for none), and
`SplitColon` splits a colon-separated path list.

## In place, verified (phase 1) {#phase-1}

A value that fits is written **in place**: into the slot the linker reserved,
zero-padded. A value that does not fit makes the file grow (phase 2, below); a
file that cannot be grown refuses with `ErrNoSpace` (exit 1) and nothing is
written. A value is never truncated.

| patchelf flag | elfpatch |
|---------------|----------|
| `--print-interpreter`, `--print-rpath`, `--print-needed`, `--print-soname` | same output (`--print-soname` prints nothing, exit 0, when there is none or the file is not a shared object, as patchelf does) |
| `--remove-rpath` | removes the entry (later dynamic entries shift down, as patchelf does) |
| `--shrink-rpath` | as patchelf: keeps non-absolute entries (`$ORIGIN/...`), drops absolute or empty entries that provide no not-yet-found `DT_NEEDED` library (since v0.6.0) |
| `--allowed-rpath-prefixes a:b` | with `--shrink-rpath`, also drops absolute entries under none of these prefixes (since v0.6.0) |
| `--remove-needed` | removes the entries; no match is not an error |
| `--version`, `--output FILE`, `--dry-run` | yes (`--dry-run` is ours) |
| `--interpreter` | alias of `--set-interpreter`, as in patchelf; an empty value (or an empty `@FILE`) changes nothing, the FILE still being opened and parsed (since v0.8.0) |
| `--debug`, `PATCHELF_DEBUG` | accepted, no effect: elfpatch prints nothing extra (since v0.8.0) |
| `--no-sort`, `--no-clobber-old-sections` | accepted for an edit in place, where patchelf ignores them too; **refused** (exit 1, nothing written) when the edit grows the file, because patchelf's unsorted layout is not implemented (since v0.8.0) |

### Command line, as patchelf 0.19.3 {#cli}

Since v0.8.0 these behaviours are taken from patchelf 0.19.3 and checked against
it, vector by vector, by `TestDifferentialCLI` (32 and 64 bits, both byte orders):

- **`@FILE`.** `--set-interpreter`, `--interpreter`, `--set-soname`,
  `--set-rpath`, `--add-rpath`, `--add-needed`, `--remove-needed` and `--output`
  read their value from the file when it starts with `@`: the file's bytes, a
  trailing newline included. `--replace-needed`, `--allowed-rpath-prefixes`,
  `--page-size` and the FILE arguments are taken literally. Where patchelf reads
  anything, elfpatch bounds it: a missing or unreadable file, a directory or other
  non-regular file, a file over 4 MiB or one holding a NUL byte is an error (exit
  1, nothing written); a FIFO is refused without being opened, so it cannot hang.
- **`--output` always writes.** With nothing to change (`--set-rpath` to the
  current value, `--remove-needed` of a library not needed, `--print-*`, or
  `--output` alone) the input is still copied to the output, atomically, and
  verified like any other write. elfpatch keeps the input's mode; patchelf
  0.19.3 does not (a 0751 input gave a 0755 output). `--dry-run` writes nothing.
- **No `.dynamic`.** `--print-rpath`, `--print-needed` and `--print-soname` (on a
  shared object) of a file with no dynamic section fail with exit 1 and "no
  .dynamic: the input file is most likely statically linked", as patchelf does.
  elfpatch tests for `PT_DYNAMIC`, patchelf for the `.dynamic` section; the two
  differ only on a file that has one without the other.

Two deliberate differences from patchelf:

- An **empty library name** for `--add-needed`, given directly or through an
  empty `@FILE`, is refused (exit 1, nothing written), because an entry naming
  the empty string is never what the caller meant. patchelf 0.19.3 accepts it,
  exits 0 and changes the file.
- A **dangling symlink** at the `--output` path is replaced by the output file,
  since there is no target to write through. A symlink that resolves is written
  through (the link stays and the file it points to is replaced). The dangling
  case is not in the differential lane.

With several operations on one command line, elfpatch applies them in patchelf's
order: soname, interpreter, one rpath operation (shrink, else remove, else set,
else add), remove-needed, replace-needed, add-needed.

## What every write checks {#checks}

- **Parsing is by program headers** (`PT_INTERP`, `PT_DYNAMIC`, `PT_LOAD`), for
  32-bit and 64-bit files in both byte orders, so it works on stripped files with
  no section headers. Every offset and size is checked against the file length
  without overflowing `uint64`, and the file is capped at 2 GiB so it is safe on
  32-bit hosts.
- **Shared strings are never overwritten.** Linkers merge string tails in
  `.dynstr`. Zero-padding a slot that another name points into would corrupt that
  name, so such an edit does not go in place: it grows (below), or, where the file
  cannot grow, is refused (`ErrAmbiguous`).
- **Two more layouts are refused since v0.8.1.** A file whose version records
  (Vernaux/Verdaux) visit more entries than the file has bytes, as when many
  records share one long chain, is refused (`ErrCorrupt`; `ErrVerify` in the
  verifier); such a 1 MiB file took 17.9 s in `ReplaceNeeded` and is now refused in
  about 20 ms. And `ReplaceNeeded` refuses (`ErrAmbiguous`) a file where
  `DT_HASH`, `DT_GNU_HASH` or a `.dynamic` entry overlaps the needed string it
  would change.
- **Writes are atomic.** A temporary file in the same directory is created from
  the original, only the edited byte ranges are written into it, the mode
  (including setuid) is applied, and it is renamed over the target. A symlink is
  followed, so the link survives. `--output` writes elsewhere instead.
- **The result is verified before the rename.** The temporary file is re-parsed
  and compared with the input: same length, byte-identical outside the ranges the
  edit declared, the declared ranges holding exactly the intended bytes, and every
  field the edit did not target reading back unchanged. Otherwise the edit fails
  with `ErrVerify` and nothing is renamed.
- **The parser is fuzzed.** `FuzzParse` feeds arbitrary bytes to the parser and to
  every edit and the verifier; the corpus is committed, and CI replays it and
  fuzzes for 60 seconds per run.

## Phase 2: growth, the way patchelf does it {#phase-2}

Since v0.3.0 a value that does not fit grows the file. The layout engine is a port
of the section-replacement half of **patchelf 0.19.3** (`replaceSection`,
`rewriteSectionsLibrary`, `rewriteSectionsExecutable`, `shiftFile`,
`trimLoadSegments`, `normalizeNoteSegments`, `rewriteHeaders`):

- The new string is appended to `.dynstr` (or `.interp` is rewritten, or an entry
  is added at the top of `.dynamic`), and the section that grew is replaced by a
  larger copy placed in new space.
- A **shared library** gets that space at the end of the file, in a new `PT_LOAD`
  after the last page, or by extending the last `PT_LOAD` when it is read-write and
  ends where the file does.
- An **executable** cannot move its code, so the sections in front of it
  (`.interp`, notes, hash tables, `.dynsym`, `.dynstr`) move into the header page,
  the rest of the file shifts by whole pages, and the header `PT_LOAD` is reused or
  split into its own read-write one.
- The **page size** comes from `e_machine` (64 KiB for aarch64, ppc, mips, ia64,
  alpha, tilegx and loongarch; 8 KiB for sparc; 4 KiB otherwise) or from
  `--page-size`.
- The program and section headers are rewritten and sorted, the addresses in
  `.dynamic` follow their sections, and `st_shndx` follows the new section order.

ELF32 and ELF64, both byte orders, executables and shared libraries. Growth needs
section headers, as patchelf does.

| patchelf flag | elfpatch |
|---------------|----------|
| `--set-interpreter` | in place when it fits (patchelf always relocates), else `.interp` moves |
| `--set-rpath` (`--force-rpath`) | in place when it fits and nothing else shares the string, else appended to `.dynstr`; no entry yet: a `DT_RUNPATH` (`DT_RPATH`) is added |
| `--add-rpath DIRS` | `old:DIRS` set as above; adds a `DT_RUNPATH` when there is none |
| `--set-soname` | shared objects only (patchelf ignores it on `ET_EXEC`); adds `DT_SONAME` when there is none |
| `--add-needed LIB` | repeatable; sorted, added at the **top** of `.dynamic`, so they are searched first |
| `--replace-needed OLD NEW` | in place when it fits and is unshared, else appended; the version-needed file names follow |
| `--page-size N` | page size for the layout |

Not done, and refused with nothing written: `--clear-symbol-version`,
`--rename-dynamic-symbols`, `--build-resolution-cache`, a file with a
`.note.nixos.ldcache` note, and `.gnu.version_r` names that live outside
`.dynstr`. (`--set-os-abi`, `--add-debug-tag` and `--no-default-lib` were on this
list until v0.9.0; see below.)

Since v0.7.0, a file carrying both `DT_RPATH` and `DT_RUNPATH` is edited as
patchelf does (`modifyRPath`, patchelf.cc 1809-1970): `--print-rpath` shows the
`DT_RUNPATH`; `--set-rpath`, `--add-rpath` and `--shrink-rpath` edit the
`DT_RUNPATH`. When the new value does not fit, or the old string is shared (as
when both entries point at it), a new string is appended and both entries point
at it; otherwise the `DT_RUNPATH` string is overwritten in place and a
`DT_RPATH` with its own string keeps its old value. To clear both, use
`--remove-rpath`, which removes both. `--force-rpath` converts the `DT_RUNPATH`
into a `DT_RPATH`, which leaves two `DT_RPATH` entries, as in patchelf. With
several entries of one tag, the last one wins. Earlier versions refused
`--set-rpath` on such a file.

## OS ABI, executable stack, `DF_1_NODEFLIB`, `DT_DEBUG` (v0.9.0) {#v090}

Since v0.9.0 elfpatch has the seven flags patchelf had and it lacked. They combine
with every edit that grows the file, and the check after writing compares the
declared changes. As in patchelf, a `--print-*` flag wins over the matching edit.

| flag | what it does |
|------|--------------|
| `--print-os-abi` | prints `EI_OSABI` by name, with patchelf's names, or in hexadecimal when the value has no name |
| `--set-os-abi ABI` | sets `EI_OSABI` in place; an unknown name is refused |
| `--print-execstack` | prints `execstack: X` (executable), `execstack: -` (not) or `execstack: ?` (no `PT_GNU_STACK` header) |
| `--clear-execstack`, `--set-execstack` | clear or set `PF_X` of `PT_GNU_STACK`, in place; without one, reuse a spare `PT_NULL` or (since v0.10.0) grow the program header table (see below) |
| `--no-default-lib` | ORs `DF_1_NODEFLIB` into `DT_FLAGS_1`; adds the entry (growing the file) when there is none |
| `--add-debug-tag` | adds `DT_DEBUG` (growing the file); nothing happens when it is present |

```sh
elfpatch --print-os-abi bin/tool                 # System V
elfpatch --set-os-abi GNU bin/tool
elfpatch --print-os-abi bin/tool                 # Linux (patchelf's spelling of GNU)
elfpatch --print-execstack bin/tool
elfpatch --clear-execstack bin/tool
elfpatch --no-default-lib --add-debug-tag bin/tool
```

Differences from patchelf, all deliberate:

- `--set-execstack` and `--clear-execstack` use the `PT_GNU_STACK` header, else a
  spare `PT_NULL` one (initialised whole: type, flags, alignment 1). **Since
  v0.10.0**, a file with neither gets a new `PT_GNU_STACK` entry, and usually a
  new `PT_LOAD` as well, as with any growth of a shared object, so `e_phnum` can
  grow by two. When the file has a `PT_PHDR`, the first `PT_LOAD` is extended to
  cover the grown table, where patchelf leaves it short of it. An `ET_EXEC` with
  neither header is still refused (`ErrNoSpace`, exit 1, field `execstack`), alone
  or combined with another edit, and so is an `ET_DYN` without section headers
  (exit 1, `no section headers: growing needs them`). A file without section
  headers that already has a `PT_GNU_STACK` or a spare `PT_NULL` is edited in
  place. In v0.9.x every file with
  neither header was refused, printing `execstack needs 1 bytes but the slot holds
  0, and the file cannot be grown: no PT_GNU_STACK and no spare program header`.
- **Since v0.10.0** a refused edit leaves the `File` exactly as it was, image and
  parsed state: every editing method runs as one transaction, so a later edit in
  the same `Patch` callback behaves as if the refused one had not been tried.
- On **big-endian** files `--no-default-lib` writes `DF_1_NODEFLIB` (`0x800`) in the
  file's byte order. patchelf 0.19.3 writes it in the wrong one.
- `--add-needed ""` and `@<(cmd)` or pipe arguments are refused.
- When the entry is missing, `--no-default-lib` and `--add-debug-tag` grow the
  file and so need section headers, like every growing edit (without them the
  edit is refused, exit 1, nothing written). When `DT_FLAGS_1` or `DT_DEBUG`
  already exists they edit in place, or do nothing, and need none.

Also fixed in v0.9.0: the temporary file used when `--output` is a FIFO or a
device stays at mode 0600, and no longer takes the input file's mode.

### What "verified" means for a grown file {#grown-verify}

The byte-range check of phase 1 cannot judge a file whose layout changed, so the
temporary file is judged by structure before the rename: it re-parses; the ELF
header is unchanged but for the table offsets and counts; every section keeps its
type, flags, links and contents (only `.interp`, `.dynstr` and `.dynamic` may
change size, `.dynstr` only by appending); a section whose address changed must be
one patchelf may move; symbols and version names read as before; every untouched
field of the snapshot reads back unchanged; and the program headers describe the
new file (each allocated section in a `PT_LOAD` at the offset its address implies,
with the permissions its flags need; `PT_INTERP`, `PT_DYNAMIC` and `PT_PHDR`
matching; no overlapping or writable-and-executable segment added). Anything else
is `ErrVerify`.

## Reading section headers {#sections}

Since v0.5.0, `File.Sections()` returns the section headers (name, type, flags,
address, file offset, size) in file order, read with the decoder the growing
edits use; a section that lies outside the image is refused with `ErrCorrupt`,
and an image without a section table (a stripped binary) with `ErrUnsupported`. [fwimg](../fwimg) uses it for `-j` / `-R`.

## MIPS {#mips}

Since v0.6.0, MIPS files are edited as patchelf edits them. Removing an entry
in place keeps `DT_MIPS_RLD_MAP_REL` (relative to its own `.dynamic` slot)
pointing at `.rld_map`, and the verifier refuses an edit that does not. Growth
moves `.MIPS.xhash` together with `DT_MIPS_XHASH`, and `PT_MIPS_REGINFO` keeps
describing `.reginfo`. CI runs the differential tests against patchelf on
cross-built MIPS files under qemu.

## Tested against patchelf {#differential}

`differential_test.go` and `differential_growth_test.go` build real ELF files with
gcc (executables, PIE and not, and shared libraries), apply the same edit with
patchelf and with elfpatch, and compare what `readelf -d -l -V` reports (`NEEDED`,
`SONAME`, `RPATH`, `RUNPATH`, the interpreter, the version-needed file names, the
kinds of program header), every `--print-*` output byte for byte, and that `readelf`
has no complaint about the result. Then **the edited program is run** with no
`LD_LIBRARY_PATH`; for a library, a program is linked against the edited library
and run. In-place edits must not grow the file; growth cases cover long
interpreters and rpaths, an rpath where there is none, `--add-needed`,
`--set-soname`, `--replace-needed` with version needs, `--page-size` and
combinations.

It runs in CI on Ubuntu against the patchelf from apt, where it is required, and a
second job runs the growth cases against **patchelf 0.19.3 built from its tag**,
requiring the same `PT_LOAD` flags, the same file size and the same program and
section header tables as that release. On a machine without Linux, gcc, readelf or
patchelf it skips and says why. Nothing binary is committed: the fixtures are built
from small C files at test time, and the synthetic images (`internal/elfgen`, every
class and byte order, both layouts) cover what gcc cannot build here.

`FuzzGrow` feeds arbitrary bytes to the layout engine, the growth edits and the
verifier; its corpus is committed and CI fuzzes it for 60 seconds per run.

## Performance {#performance}

Measured single core, against patchelf, on the same files. On a 16 KiB file
elfpatch is slower, because a Go process starts slower than a C one; on large
files it is faster for prints and close to patchelf for edits. The numbers, the
machine and the method are in the
[README](https://github.com/go-binfmt/elfpatch#benchmark), and the small-file gap
is tracked in
[go-binfmt/elfpatch#2](https://github.com/go-binfmt/elfpatch/issues/2).

Growth (CI runner, single core, patchelf 0.18.0, medians of 60 interleaved
rounds): patchelf / elfpatch is 0.6x on 16 KiB files, 0.6-0.9x on 4 MiB files
(an open defect,
[go-binfmt/elfpatch#7](https://github.com/go-binfmt/elfpatch/issues/7)) and 1.2x
on 32 MiB files, for `--set-rpath`, `--add-needed` and `--set-interpreter`.

Licensed BSD-3-Clause.
