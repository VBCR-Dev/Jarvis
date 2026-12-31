//go:build race

package memory

// The race detector slows SQLite, which is compiled Go here, several times
// over. The bound below is about a normal build.
const raceSlowdown = 10
