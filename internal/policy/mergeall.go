package policy

// Job is one path for a driver to merge. Base, Ours and Theirs are blob
// IDs as in Merge, empty for a side without the path.
type Job struct {
	Rule               Rule
	Path               string
	Base, Ours, Theirs string
}

// Blobs reads and writes blobs of the caller's repository.
type Blobs interface {
	ReadBlob(oid string) ([]byte, error)
	WriteBlob(b []byte) (string, error)
}

// MergeAll merges jobs in order and returns their answers, each clean one
// with its written blob ID.
func (d *Drivers) MergeAll(blobs Blobs, jobs []Job) ([]Merged, error) {
	out := make([]Merged, len(jobs))
	for i, j := range jobs {
		var sides [3][]byte
		for k, oid := range []string{j.Base, j.Ours, j.Theirs} {
			if oid == "" {
				continue
			}
			b, err := blobs.ReadBlob(oid)
			if err != nil {
				return nil, err
			}
			sides[k] = b
		}
		m, err := d.Merge(j.Rule, j.Path, sides[0], sides[1], sides[2])
		if err != nil {
			return nil, err
		}
		if m.Clean {
			oid, err := blobs.WriteBlob(m.Content)
			if err != nil {
				return nil, err
			}
			m.OID = oid
		}
		out[i] = m
	}
	return out, nil
}
