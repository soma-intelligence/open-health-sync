// SPDX-License-Identifier: AGPL-3.0-only

// Package uploads receives large files in resumable chunks and imports them
// on the server: today the Apple Health "Export All Health Data" archive
// (export.zip, often 0.5 to 5 GB) a person uploads from a browser.
//
// An upload is declared first (size and SHA-256), then sent in chunks of
// ChunkSize bytes, in order. Each chunk is one object of the raw store under
// uploads/<tenant>/<user>/<upload>/, sealed to the user's key like every raw
// object, so the file is never held in memory and never written in clear.
// The running SHA-256 state is kept with the upload, so a resume needs no
// rereading and completing checks the hash at once.
//
// Completing an upload queues an import. The Worker reads the archive
// through an io.ReaderAt over the chunks (a few chunks cached), converts it
// with connectors/applehealth/export exactly as `ohs import apple-health`
// does, and stores each part with collect.StorePart: the same checks, the
// same sealing, the same raw_objects rows and ETL jobs as an upload from the
// iOS app. Parts are addressed by the export's BatchID and deduplicated by
// content, so importing the same export again (from the browser or the CLI)
// stores nothing twice.
//
// Nothing here logs a health value: only ids, sizes, counts and states.
package uploads
