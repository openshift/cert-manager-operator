package http01proxy

import (
	"time"

	configv1 "github.com/openshift/api/config/v1"
)

var (
	infrastructureGVK = configv1.SchemeGroupVersion.WithKind("Infrastructure")
)

const (
	http01proxyCommonName = "cert-manager-http01-proxy"
	ControllerName        = http01proxyCommonName + "-controller"

	controllerProcessedAnnotation = "operator.openshift.io/http01-proxy-processed"
	finalizer                     = "http01proxy.openshift.operator.io/" + ControllerName
	defaultRequeueTime            = time.Second * 30

	http01proxyObjectName    = "cluster"
	infrastructureObjectName = "cluster"

	machineConfigName = "98-nftables-crtmgr-http01-dnat"

	// nftRulesFilePath and dnatUnitName are the file and systemd unit that
	// the MachineConfig template writes; TestRenderedMachineConfigMatchesNodeDisruptionNames
	// keeps them in sync with bindata/http01proxy/machineconfig.yaml.tmpl.
	nftRulesFilePath = "/etc/sysconfig/nftables-crtmgr-http01.conf"
	dnatUnitName     = "crtmgr-http01-dnat.service"

	// machineConfigurationName is the cluster-scoped MachineConfiguration
	// (machineconfigurations.operator.openshift.io) that holds node
	// disruption policies.
	machineConfigurationName = "cluster"

	// machineConfigFingerprintAnnotation records the fingerprint of the last
	// applied rendered spec; see setMachineConfigFingerprint for why the spec
	// is compared via this annotation rather than directly.
	machineConfigFingerprintAnnotation = "operator.openshift.io/http01-proxy-config-fingerprint"

	nftRulesAssetName      = "http01proxy/nftables-rules.tmpl"
	machineConfigAssetName = "http01proxy/machineconfig.yaml.tmpl"
)
