// SPDX-License-Identifier: AGPL-3.0-only

// Package intake reads the files a person uploads for a server-side import
// and turns them into what the device connectors store: readings for
// connectors/fileimport, activity files for connectors/activityfiles and
// record lines for connectors/healthconnect. The Apple Health export is read
// by connectors/applehealth/export; this package only recognizes it.
//
// A format is named by the upload (Formats) or recognized from the bytes
// (Detect): zip entries, the XML root element, the FIT header, the first
// byte of JSON, the CSV header. Nothing here touches the database or the
// raw store: the upload worker hands an io.ReaderAt over the sealed chunks,
// already opened, and stores what the Sink receives.
//
// Archives are read under Limits: entry count, total uncompressed size and
// compression ratio are checked from the central directory before any entry
// is opened (archive/zip refuses an entry that inflates past its declared
// size), an entry with an absolute or parent path is refused, and a nested
// archive is read at most one level deep and only up to MaxEntryBytes.
// encoding/xml never expands an entity a document declares.
//
// Errors carry codes (Error.Code) the API serves with a one line message.
// Nothing here logs, and no error message holds a value of the file.
package intake
