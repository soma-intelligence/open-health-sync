// SPDX-License-Identifier: AGPL-3.0-only

// Package twin is the digital twin: neural networks that read a person's own
// history and forecast what comes next, as a distribution. Two models share
// one network: the daily one (resting heart rate, sleep, steps and more, one
// to fourteen days ahead) and the glucose one (five minute steps, two hours
// ahead). A third, much smaller one takes over from the daily model for the
// steps and the heart rate of a day in progress.
//
// The networks are trained offline by ml/twin on open datasets and embedded
// with their weights. At run time everything is pure Go and local: the package
// reads no database, opens no connection and stores nothing. What a forecast
// knows of a person is what the caller passes in.
//
// The arithmetic is written twice, here and in ml/twin; golden windows keep
// the two equal. See docs/twin.md for the method and docs/twin/report.md for
// the measured accuracy.
package twin
