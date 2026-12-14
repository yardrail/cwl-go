package cwlexec

// localFiles returns cfg (a fresh one for nil) reading through [LocalResolver] unless it names a resolver
// of its own: the fixtures these tests run live on the local disk.
func localFiles(cfg *Config) *Config {
	if cfg == nil {
		cfg = &Config{}
	}

	if cfg.OutputResolver == nil {
		cfg.OutputResolver = LocalResolver()
	}

	return cfg
}

// localPathMap is [NewPathMap] reading its sources through [LocalResolver].
func localPathMap(workdir, staging string) *PathMap {
	m := NewPathMap(workdir, staging)
	m.SetResolver(LocalResolver())

	return m
}

// localContainerPathMap is [NewContainerPathMap] onto the test tool directories, reading its sources
// through [LocalResolver].
func localContainerPathMap(hostWorkdir, hostStaging string) *PathMap {
	m := NewContainerPathMap(hostWorkdir, hostStaging, pmcToolWork, pmcToolStage)
	m.SetResolver(LocalResolver())

	return m
}
