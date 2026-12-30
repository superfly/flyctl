package scanner

func configureNuxt(sourceDir string, config *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("nuxt.config.ts")) {
		return nil, nil
	}

	// Wait until the Nuxt scanner so a frontend can't take precedence
	// over a backend or an existing Dockerfile.
	if info, err := scanJSFramework(sourceDir, config, nuxtStarter); info != nil || err != nil {
		return info, err
	}

	env := map[string]string{
		"PORT": "8080",
	}

	s := &SourceInfo{
		Family:       "NuxtJS",
		Port:         8080,
		SkipDatabase: true,
		Env:          env,
	}

	s.Files = templates("templates/nuxtjs")

	// detect node.js version properly...
	if nodeS, err := configureNode(sourceDir, config); err == nil && nodeS != nil {
		s.Runtime = nodeS.Runtime
	}

	return s, nil
}
