package execs

// identity is who a run starts as.
type identity struct {
	uid, gid uint32
	groups   []uint32
}
