//! A minimal stored (uncompressed) ZIP writer, written by hand.
//!
//! The Bun instance-transfer export writes its archive with fflate's
//! `Zip` + `ZipPassThrough` (`writeZipEffect` in
//! `instance-transfer-service.ts`): every entry is stored, never
//! deflated, and workspace files carry Unix mode attributes
//! (`os = 3`, `attrs = 0o100755`/`0o100644 << 16`). This module
//! reproduces exactly that subset — local headers, central directory,
//! end-of-central-directory, CRC-32 (IEEE) — with no new crate, so
//! the export lane does not grow the dependency tree for one archive
//! format. Readers (fflate on import, any unzip) only need the stored
//! method; there is no ZIP64, no data descriptor, no extra field and
//! no archive comment, and entry counts/sizes beyond the classic
//! limits are an error instead of a silent truncation.
//!
//! Entry timestamps are fixed at the DOS epoch (1980-01-01) instead
//! of fflate's "now": nothing in the transfer format reads them, and
//! a fixed stamp keeps exports reproducible byte for byte.

use std::io::{self, Write};

/// One entry to store: archive name (`/`-separated), payload, and —
/// for workspace files, like the Bun — whether the source file was
/// executable. `None` writes no Unix attributes at all, matching the
/// entries the Bun leaves without `os`/`attrs` (manifest, avatar,
/// skill files).
pub struct ZipEntry<'a> {
    pub name: &'a str,
    pub data: &'a [u8],
    pub executable: Option<bool>,
}

/// CRC-32 (IEEE 802.3, reflected) lookup table, built at compile time.
const CRC_TABLE: [u32; 256] = {
    let mut table = [0u32; 256];
    let mut i = 0;
    while i < 256 {
        let mut crc = i as u32;
        let mut bit = 0;
        while bit < 8 {
            crc = if crc & 1 != 0 {
                0xEDB8_8320 ^ (crc >> 1)
            } else {
                crc >> 1
            };
            bit += 1;
        }
        table[i] = crc;
        i += 1;
    }
    table
};

/// CRC-32 of `data`, the checksum ZIP stores per entry.
pub fn crc32(data: &[u8]) -> u32 {
    let mut crc = 0xFFFF_FFFFu32;
    for byte in data {
        crc = CRC_TABLE[((crc ^ u32::from(*byte)) & 0xFF) as usize] ^ (crc >> 8);
    }
    crc ^ 0xFFFF_FFFF
}

/// DOS date for 1980-01-01; the time half is midnight (0).
const DOS_DATE: u16 = (1 << 5) | 1;
/// Version needed/made-by base: 2.0, what fflate stamps.
const VERSION: u16 = 20;
/// General-purpose flag bit 11: the entry name is UTF-8.
const FLAG_UTF8: u16 = 0x0800;

/// What the central directory repeats from each local header.
struct Central {
    name: String,
    flags: u16,
    crc: u32,
    size: u32,
    offset: u32,
    executable: Option<bool>,
}

/// Streaming stored-ZIP writer: entries are appended as they are
/// read, so a 100 MiB export never holds the whole archive (plus its
/// inputs) in memory at once.
pub struct ZipWriter<W: Write> {
    out: W,
    written: u64,
    central: Vec<Central>,
}

impl<W: Write> ZipWriter<W> {
    pub fn new(out: W) -> Self {
        ZipWriter {
            out,
            written: 0,
            central: Vec::new(),
        }
    }

    /// Bytes written so far (local headers + payloads, and after
    /// [`ZipWriter::finish`] the whole archive).
    pub fn written(&self) -> u64 {
        self.written
    }

    fn push(&mut self, bytes: &[u8]) -> io::Result<()> {
        self.out.write_all(bytes)?;
        self.written += bytes.len() as u64;
        Ok(())
    }

    /// Append one stored entry.
    pub fn add(&mut self, entry: &ZipEntry) -> io::Result<()> {
        let name = entry.name.as_bytes();
        let size = u32::try_from(entry.data.len()).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "zip entry exceeds 4 GiB")
        })?;
        let name_len = u16::try_from(name.len()).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "zip entry name too long")
        })?;
        let offset = u32::try_from(self.written).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "zip archive exceeds 4 GiB")
        })?;
        let flags = if entry.name.is_ascii() { 0 } else { FLAG_UTF8 };
        let crc = crc32(entry.data);

        let mut header = Vec::with_capacity(30);
        header.extend_from_slice(&0x0403_4B50u32.to_le_bytes()); // local file header
        header.extend_from_slice(&VERSION.to_le_bytes());
        header.extend_from_slice(&flags.to_le_bytes());
        header.extend_from_slice(&0u16.to_le_bytes()); // method: stored
        header.extend_from_slice(&0u16.to_le_bytes()); // DOS time
        header.extend_from_slice(&DOS_DATE.to_le_bytes());
        header.extend_from_slice(&crc.to_le_bytes());
        header.extend_from_slice(&size.to_le_bytes()); // compressed
        header.extend_from_slice(&size.to_le_bytes()); // uncompressed
        header.extend_from_slice(&name_len.to_le_bytes());
        header.extend_from_slice(&0u16.to_le_bytes()); // extra length
        self.push(&header)?;
        self.push(name)?;
        self.push(entry.data)?;
        self.central.push(Central {
            name: entry.name.to_string(),
            flags,
            crc,
            size,
            offset,
            executable: entry.executable,
        });
        Ok(())
    }

    /// Write the central directory and end record; returns the total
    /// archive size.
    pub fn finish(mut self) -> io::Result<u64> {
        let count = u16::try_from(self.central.len()).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "too many zip entries")
        })?;
        let directory_offset = u32::try_from(self.written).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "zip archive exceeds 4 GiB")
        })?;
        // Take the records out so `push` can borrow the writer again.
        let central = std::mem::take(&mut self.central);
        for record in &central {
            let name = record.name.as_bytes();
            // Unix creator + mode only where the Bun sets them.
            let (made_by, attrs) = match record.executable {
                Some(executable) => {
                    let mode: u32 = if executable { 0o100755 } else { 0o100644 };
                    ((3u16 << 8) | VERSION, mode << 16)
                }
                None => (VERSION, 0),
            };
            let mut header = Vec::with_capacity(46);
            header.extend_from_slice(&0x0201_4B50u32.to_le_bytes()); // central directory
            header.extend_from_slice(&made_by.to_le_bytes());
            header.extend_from_slice(&VERSION.to_le_bytes());
            header.extend_from_slice(&record.flags.to_le_bytes());
            header.extend_from_slice(&0u16.to_le_bytes()); // method: stored
            header.extend_from_slice(&0u16.to_le_bytes()); // DOS time
            header.extend_from_slice(&DOS_DATE.to_le_bytes());
            header.extend_from_slice(&record.crc.to_le_bytes());
            header.extend_from_slice(&record.size.to_le_bytes());
            header.extend_from_slice(&record.size.to_le_bytes());
            header.extend_from_slice(&(name.len() as u16).to_le_bytes());
            header.extend_from_slice(&0u16.to_le_bytes()); // extra length
            header.extend_from_slice(&0u16.to_le_bytes()); // comment length
            header.extend_from_slice(&0u16.to_le_bytes()); // disk number start
            header.extend_from_slice(&0u16.to_le_bytes()); // internal attributes
            header.extend_from_slice(&attrs.to_le_bytes());
            header.extend_from_slice(&record.offset.to_le_bytes());
            self.push(&header)?;
            self.push(name)?;
        }
        let directory_size = (self.written - u64::from(directory_offset)) as u32;
        let mut end = Vec::with_capacity(22);
        end.extend_from_slice(&0x0605_4B50u32.to_le_bytes()); // end of central directory
        end.extend_from_slice(&0u16.to_le_bytes()); // this disk
        end.extend_from_slice(&0u16.to_le_bytes()); // directory disk
        end.extend_from_slice(&count.to_le_bytes()); // entries on this disk
        end.extend_from_slice(&count.to_le_bytes()); // entries total
        end.extend_from_slice(&directory_size.to_le_bytes());
        end.extend_from_slice(&directory_offset.to_le_bytes());
        end.extend_from_slice(&0u16.to_le_bytes()); // comment length
        self.push(&end)?;
        self.out.flush()?;
        Ok(self.written)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn u16_at(bytes: &[u8], at: usize) -> u16 {
        u16::from_le_bytes([bytes[at], bytes[at + 1]])
    }

    fn u32_at(bytes: &[u8], at: usize) -> u32 {
        u32::from_le_bytes([bytes[at], bytes[at + 1], bytes[at + 2], bytes[at + 3]])
    }

    #[test]
    fn crc32_matches_the_known_check_value() {
        // The CRC-32/ISO-HDLC check value for "123456789".
        assert_eq!(crc32(b"123456789"), 0xCBF4_3926);
        assert_eq!(crc32(b""), 0);
    }

    #[test]
    fn stored_archive_has_local_central_and_end_records() {
        let mut bytes = Vec::new();
        let mut writer = ZipWriter::new(&mut bytes);
        for (name, data, executable) in [
            ("openbot-transfer.json", &b"{}"[..], None),
            ("agents/a/workspace/run.sh", &b"#!/bin/sh\n"[..], Some(true)),
            ("agents/a/workspace/notes.txt", &b"hi"[..], Some(false)),
        ] {
            writer
                .add(&ZipEntry {
                    name,
                    data,
                    executable,
                })
                .expect("entry");
        }
        let size = writer.finish().expect("finish");
        assert_eq!(size as usize, bytes.len());

        // Local header of the first entry: stored, CRC of "{}".
        assert_eq!(u32_at(&bytes, 0), 0x0403_4B50);
        assert_eq!(u16_at(&bytes, 8), 0, "stored method");
        assert_eq!(u32_at(&bytes, 14), crc32(b"{}"));
        assert_eq!(u32_at(&bytes, 18), 2);
        assert_eq!(u32_at(&bytes, 22), 2);
        let name_len = u16_at(&bytes, 26) as usize;
        assert_eq!(&bytes[30..30 + name_len], b"openbot-transfer.json");
        assert_eq!(&bytes[30 + name_len..32 + name_len], b"{}");

        // End record points at the central directory with 3 entries.
        let end = bytes.len() - 22;
        assert_eq!(u32_at(&bytes, end), 0x0605_4B50);
        assert_eq!(u16_at(&bytes, end + 8), 3);
        assert_eq!(u16_at(&bytes, end + 10), 3);
        let directory = u32_at(&bytes, end + 16) as usize;
        assert_eq!(u32_at(&bytes, end + 12) as usize, end - directory);

        // Walk the central directory: names, offsets, Unix attrs.
        let mut at = directory;
        let mut seen = Vec::new();
        for _ in 0..3 {
            assert_eq!(u32_at(&bytes, at), 0x0201_4B50);
            let made_by = u16_at(&bytes, at + 4);
            let name_len = u16_at(&bytes, at + 28) as usize;
            let attrs = u32_at(&bytes, at + 38);
            let offset = u32_at(&bytes, at + 42) as usize;
            assert_eq!(u32_at(&bytes, offset), 0x0403_4B50, "local offset");
            seen.push((
                String::from_utf8(bytes[at + 46..at + 46 + name_len].to_vec()).expect("name"),
                made_by,
                attrs,
            ));
            at += 46 + name_len;
        }
        assert_eq!(at, end);
        assert_eq!(seen[0].0, "openbot-transfer.json");
        assert_eq!(seen[0].2, 0, "no Unix attrs without executable");
        assert_eq!(seen[1].1 >> 8, 3, "Unix creator for workspace files");
        assert_eq!(seen[1].2, 0o100755 << 16);
        assert_eq!(seen[2].2, 0o100644 << 16);
    }

    #[test]
    fn non_ascii_names_set_the_utf8_flag() {
        let mut bytes = Vec::new();
        let mut writer = ZipWriter::new(&mut bytes);
        writer
            .add(&ZipEntry {
                name: "agents/a/workspace/anotação.txt",
                data: b"x",
                executable: Some(false),
            })
            .expect("entry");
        writer.finish().expect("finish");
        assert_eq!(u16_at(&bytes, 6), FLAG_UTF8);
    }
}
