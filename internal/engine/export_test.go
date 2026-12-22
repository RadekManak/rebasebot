package engine

// OnWrite calls f before each change to a session's files.
func OnWrite(f func(path string)) { beforeWrite = f }
