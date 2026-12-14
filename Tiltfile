# Copyright SAP SE
# SPDX-License-Identifier: Apache-2.0

# For Pylance to not complain around:
# type: ignore

analytics_settings(False)

# Guard against deploying to a shared/prod cluster by accident. Both `tilt up`
# and `tilt down` evaluate this Tiltfile, so failing here aborts either one
# before we touch the cluster (the kubectl calls below would otherwise hit it).
#
# The current kubectl context must be in the safe list, otherwise we bail out.
# The defaults cover the common local clusters; extend the list for your own
# throwaway clusters via TILT_SAFE_CONTEXTS (comma-separated), e.g.
#   TILT_SAFE_CONTEXTS="my-dev-cluster,another-sandbox" tilt up
DEFAULT_SAFE_CONTEXTS = [
    'kind',
    'kind-kind',
    'docker-desktop',
    'minikube',
    'rancher-desktop',
    'orbstack',
    'k3d',
    'colima',
]

safe_contexts = list(DEFAULT_SAFE_CONTEXTS)
for ctx in os.getenv('TILT_SAFE_CONTEXTS', '').split(','):
    ctx = ctx.strip()
    if ctx:
        safe_contexts.append(ctx)

current_context = k8s_context()
if current_context not in safe_contexts:
    fail(
        ('Refusing to run against kubectl context "{}": it is not in the safe ' +
        'list ({}). This guards against accidentally deploying to a shared or ' +
        'production cluster. Switch to a local/throwaway context, or add this ' +
        'one via TILT_SAFE_CONTEXTS="{}".').format(
            current_context,
            ', '.join(safe_contexts),
            current_context,
        )
    )

# Tell Tilt the current context is allowed (we have already validated it above),
# so its own built-in remote-cluster guard does not fire for e.g. k3d/colima
# contexts added through TILT_SAFE_CONTEXTS.
allow_k8s_contexts(current_context)

# Use the ACTIVE_DEPLOYMENTS env var to select which Cortex bundles to deploy.
ACTIVE_DEPLOYMENTS_ENV = os.getenv(
    'ACTIVE_DEPLOYMENTS',
    'nova,manila,cinder,ironcore,pods,placement',
)
if ACTIVE_DEPLOYMENTS_ENV == "":
    ACTIVE_DEPLOYMENTS = [] # Catch "".split(",") = [""]
else:
    ACTIVE_DEPLOYMENTS = ACTIVE_DEPLOYMENTS_ENV.split(',')

if not os.getenv('TILT_VALUES_PATH'):
    fail("TILT_VALUES_PATH is not set.")
if not os.path.exists(os.getenv('TILT_VALUES_PATH')):
    fail("TILT_VALUES_PATH "+ os.getenv('TILT_VALUES_PATH') + " does not exist.")
tilt_values = [os.getenv('TILT_VALUES_PATH')]

tilt_overrides = os.getenv('TILT_OVERRIDES_PATH')
if tilt_overrides and os.path.exists(tilt_overrides):
    tilt_values.append(tilt_overrides)

# Build a list of --set overrides from environment variables
# Check for environment variables with CORTEX_ prefix and convert them to Helm set overrides
# CORTEX_AAA_BBB_CCC will be converted to AAA.BBB.CCC=value
env_set_overrides = []

print("=== Scanning for CORTEX_ environment variables ===")
for env_key in os.environ:
    if env_key.startswith('CORTEX_'):
        # Remove CORTEX_ prefix and convert underscores to dots
        # CORTEX_AAA_BBB_CCC -> AAA_BBB_CCC -> AAA.BBB.CCC
        value_key = env_key[7:].replace('_', '.').lower()
        env_value = os.getenv(env_key)
        override = value_key + '=' + env_value
        env_set_overrides.append(override)
        print("  Found: " + env_key)

if len(env_set_overrides) > 0:
    print("=== Total environment overrides: " + str(len(env_set_overrides)) + " ===")
else:
    print("=== No CORTEX_ environment variables found ===")

region = os.getenv('OS_REGION_NAME')
if region:
    print("=== Deriving region-scoped URLs from OS_REGION_NAME=" + region + " ===")
    env_set_overrides.append('openstack.url=https://identity-3.' + region + '.cloud.sap/v3')
    env_set_overrides.append('prometheus.url=https://metrics-internal.scaleout.' + region + '.cloud.sap/')

load('ext://helm_resource', 'helm_resource', 'helm_repo')
helm_repo(
    'Prometheus Community Helm Repo',
    'https://prometheus-community.github.io/helm-charts',
    labels=['Repositories'],
)
helm_repo(
    'perses',
    'https://perses.github.io/helm-charts',
    labels=['Repositories'],
)

########### Certmanager
# Certmanager is required for the validating webhooks in the cortex bundles, so
# we need to deploy it before the bundles. If you don't need the webhooks locally,
# you can disable them in the values.yaml and skip deploying certmanager.
cache_dir = '.tilt/cert-manager'
cert_manager_version = 'v1.19.3'
if not os.path.exists(cache_dir):
    local('mkdir -p ' + cache_dir)
if not os.path.exists(cache_dir + '/cert-manager-' + cert_manager_version + '.yaml'):
    url = 'https://github.com/cert-manager/cert-manager/releases/download/' + cert_manager_version + '/cert-manager.yaml'
    local('curl -L ' + url + ' -o ' + cache_dir + '/cert-manager-' + cert_manager_version + '.yaml')
local('kubectl apply -f ' + cache_dir + '/cert-manager-' + cert_manager_version + '.yaml')
# Patch all three cert-manager deployments to add runAsUser for Docker Desktop compatibility
patch_json = '{"spec":{"template":{"spec":{"securityContext":{"runAsUser":1000}}}}}'
local('kubectl patch deployment cert-manager -n cert-manager --type=strategic -p \'' + patch_json + '\'')
local('kubectl patch deployment cert-manager-cainjector -n cert-manager --type=strategic -p \'' + patch_json + '\'')
local('kubectl patch deployment cert-manager-webhook -n cert-manager --type=strategic -p \'' + patch_json + '\'')
# Wait for all three deployments to be ready
local('kubectl wait --namespace cert-manager --for=condition=available deployment/cert-manager --timeout=120s')
local('kubectl wait --namespace cert-manager --for=condition=available deployment/cert-manager-cainjector --timeout=120s')
local('kubectl wait --namespace cert-manager --for=condition=available deployment/cert-manager-webhook --timeout=120s')

########### Dependency CRDs
# Make sure the local cluster is running if you are running into startup issues here.
# Versions are read from go.mod so they stay in sync automatically when Renovate bumps those deps.
def go_mod_version(module):
    for line in str(read_file('go.mod')).split('\n'):
        line = line.strip()
        if line.startswith(module + ' '):
            version = line.split()[1]
            parts = version.split('-')
            if len(parts) == 3:
                return parts[2]  # pseudo-version: extract commit SHA
            return version       # proper semver tag: use as-is
    fail('Module ' + module + ' not found in go.mod')

hypervisor_version = go_mod_version('github.com/cobaltcore-dev/openstack-hypervisor-operator')
vm_op_version = go_mod_version('github.com/cobaltcore-dev/vm-operator')

url = 'https://raw.githubusercontent.com/cobaltcore-dev/openstack-hypervisor-operator/' + hypervisor_version + '/charts/openstack-hypervisor-operator/crds/kvm.cloud.sap_hypervisors.yaml'
local('curl -L ' + url + ' | kubectl apply -f -')
url = 'https://raw.githubusercontent.com/cobaltcore-dev/vm-operator/' + vm_op_version + '/dist/files/crds/cobaltcore.cloud_virtualmachines.yaml'
local('curl -L ' + url + ' | kubectl apply -f -')

########### Cortex Manager & CRDs
docker_build('ghcr.io/cobaltcore-dev/cortex', '.',
    dockerfile='Dockerfile',
    build_args={'GOMAIN': 'cmd/manager/main.go'},
    only=['internal/', 'cmd/', 'api/', 'pkg', 'go.mod', 'go.sum', 'Dockerfile'],
)
local('sh helm/sync.sh helm/library/cortex')

########### Cortex Shim
docker_build('ghcr.io/cobaltcore-dev/cortex-shim', '.',
    dockerfile='Dockerfile',
    build_args={'GOMAIN': 'cmd/shim/main.go'},
    only=['internal/', 'cmd/', 'api/', 'pkg', 'go.mod', 'go.sum', 'Dockerfile'],
)
local('sh helm/sync.sh helm/library/cortex-shim')

########### Cortex Bundles
docker_build('ghcr.io/cobaltcore-dev/cortex-postgres', 'postgres')

# Package the lib charts locally and sync them to the bundle charts. In this way
# we can bump the lib charts locally and test them before pushing them to the OCI registry.

bundle_charts = [
    ('helm/bundles/cortex-crds', 'cortex-crds'),
    ('helm/bundles/cortex-nova', 'cortex-nova'),
    ('helm/bundles/cortex-manila', 'cortex-manila'),
    ('helm/bundles/cortex-cinder', 'cortex-cinder'),
    ('helm/bundles/cortex-ironcore', 'cortex-ironcore'),
    ('helm/bundles/cortex-pods', 'cortex-pods'),
    ('helm/bundles/cortex-placement-shim', 'cortex-placement-shim'),
]
dep_charts = {
    'cortex-crds': [
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-nova': [
        ('helm/library/cortex-postgres', 'cortex-postgres'),
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-manila': [
        ('helm/library/cortex-postgres', 'cortex-postgres'),
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-cinder': [
        ('helm/library/cortex-postgres', 'cortex-postgres'),
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-ironcore': [
        ('helm/library/cortex-postgres', 'cortex-postgres'),
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-pods': [
        ('helm/library/cortex-postgres', 'cortex-postgres'),
        ('helm/library/cortex', 'cortex'),
    ],
    'cortex-placement-shim': [
        ('helm/library/cortex-shim', 'cortex-shim'),
    ],
}

for (bundle_chart_path, bundle_chart_name) in bundle_charts:
    for (dep_chart_path, dep_chart_name) in dep_charts[bundle_chart_name]:
        print('--- Syncing dependency ' + dep_chart_name + ' into bundle ' + bundle_chart_name)
        watch_file(dep_chart_path)
        local('sh helm/sync.sh ' + dep_chart_path)
        pkg_out = str(local('helm package ' + dep_chart_path)).strip()
        gen_tgz = os.path.basename(pkg_out)
        # Always remove stale old versions of this chart (e.g. cortex-0.5.1.tgz when current is 0.9.0).
        # Uses [0-9] prefix so cortex-[0-9]*.tgz does not accidentally match cortex-postgres-*.tgz.
        local('find ' + bundle_chart_path + '/charts/ -maxdepth 1 -name "' + dep_chart_name + '-[0-9]*.tgz" ! -name "' + gen_tgz + '" -delete')
        # If the file isn't there yet, copy it over.
        if not os.path.exists(bundle_chart_path + '/charts/' + gen_tgz):
            print('Adding ' + dep_chart_name + ' to ' + bundle_chart_name)
            local('mkdir -p helm/bundles/' + bundle_chart_name + '/charts/')
            local('mv -f ' + gen_tgz + ' ' + bundle_chart_path + '/charts/')
            continue
        # If it is there, compare the files and only copy if they differ.
        cmp = 'sh helm/cmp.sh ' + gen_tgz + ' ' + bundle_chart_path + '/charts/' + gen_tgz
        cmp_result = str(local(cmp)).strip()
        if cmp_result == 'true':
            print('Skipping ' + dep_chart_name + ' as it is already up to date in ' + bundle_chart_name)
            local('rm -f ' + gen_tgz)
        else:
            print('Updating ' + dep_chart_name + ' in ' + bundle_chart_name)
            local('mkdir -p helm/bundles/' + bundle_chart_name + '/charts/')
            local('mv -f ' + gen_tgz + ' ' + bundle_chart_path + '/charts/')
for (bundle_chart_path, _) in bundle_charts:
    print('--- Final sync of bundle chart: ' + bundle_chart_path)
    local('sh helm/sync.sh ' + bundle_chart_path)


crd_extra_values = []
if 'ironcore' in ACTIVE_DEPLOYMENTS:
    crd_extra_values.extend([
        # Locally enable IronCore CRDs and rolebindings (these are not deployed by default).
        'cortex.crd.ironcore.enable=true',
        'cortex.rbac.ironcore.enable=true',
        # Tilt is weird and thus we need to set this here even when its provided in the values.
        'cortex.namePrefix=cortex-ironcore',
    ])
if 'pods' in ACTIVE_DEPLOYMENTS:
    crd_extra_values.extend([
        # Locally enable Pods CRDs and rolebindings (these are not deployed by default).
        'cortex.crd.pods.enable=true',
        'cortex.rbac.pods.enable=true',
        # Tilt is weird and thus we need to set this here even when its provided in the values.
        'cortex.namePrefix=cortex-pods',
    ])
k8s_yaml(helm('./helm/bundles/cortex-crds', name='cortex-crds', set=crd_extra_values))

if 'nova' in ACTIVE_DEPLOYMENTS:
    print("Activating Cortex Nova bundle")
    k8s_yaml(helm('./helm/bundles/cortex-nova', name='cortex-nova', values=tilt_values, set=env_set_overrides))
    k8s_resource('cortex-nova-postgresql-v18-g0', labels=['Cortex-Nova'], port_forwards=[
        port_forward(8000, 5432),
    ])
    k8s_resource('cortex-nova-scheduling-controller-manager', labels=['Cortex-Nova'], port_forwards=[
        port_forward(8001, 8080),
    ])
    k8s_resource('cortex-nova-knowledge-controller-manager', labels=['Cortex-Nova'])
    local_resource(
        'Scheduler E2E Tests (Nova)',
        '/bin/sh -c "kubectl exec deploy/cortex-nova-scheduling-controller-manager -- /main e2e-nova"',
        labels=['Cortex-Nova'],
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
    )
    local_resource(
        'Commitments E2E Tests',
        '/bin/sh -c "kubectl exec deploy/cortex-nova-scheduling-controller-manager -- /main e2e-commitments"',
        labels=['Cortex-Nova'],
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
    )

if 'manila' in ACTIVE_DEPLOYMENTS:
    print("Activating Cortex Manila bundle")
    k8s_yaml(helm('./helm/bundles/cortex-manila', name='cortex-manila', values=tilt_values, set=env_set_overrides))
    k8s_resource('cortex-manila-postgresql-v18-g0', labels=['Cortex-Manila'], port_forwards=[
        port_forward(8002, 5432),
    ])
    k8s_resource('cortex-manila-scheduling-controller-manager', labels=['Cortex-Manila'], port_forwards=[
            port_forward(8003, 8080),
    ])
    k8s_resource('cortex-manila-knowledge-controller-manager', labels=['Cortex-Manila'])
    local_resource(
        'Scheduler E2E Tests (Manila)',
        '/bin/sh -c "kubectl exec deploy/cortex-manila-scheduling-controller-manager -- /main e2e-manila"',
        labels=['Cortex-Manila'],
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
    )

if 'cinder' in ACTIVE_DEPLOYMENTS:
    k8s_yaml(helm('./helm/bundles/cortex-cinder', name='cortex-cinder', values=tilt_values, set=env_set_overrides))
    k8s_resource('cortex-cinder-postgresql-v18-g0', labels=['Cortex-Cinder'], port_forwards=[
        port_forward(8004, 5432),
    ])
    k8s_resource('cortex-cinder-scheduling-controller-manager', labels=['Cortex-Cinder'], port_forwards=[
        port_forward(8005, 8080),
    ])
    k8s_resource('cortex-cinder-knowledge-controller-manager', labels=['Cortex-Cinder'])
    local_resource(
        'Scheduler E2E Tests (Cinder)',
        '/bin/sh -c "kubectl exec deploy/cortex-cinder-scheduling-controller-manager -- /main e2e-cinder"',
        labels=['Cortex-Cinder'],
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
    )

if 'ironcore' in ACTIVE_DEPLOYMENTS:
    print("Activating Cortex IronCore bundle")
    # Deploy CRDs
    k8s_yaml('samples/ironcore/crds/compute.ironcore.dev_machines.yaml')
    k8s_yaml('samples/ironcore/crds/compute.ironcore.dev_machinepools.yaml')
    k8s_yaml('samples/ironcore/crds/compute.ironcore.dev_machineclasses.yaml')
    # Deploy IronCore controller
    k8s_yaml(helm('./helm/bundles/cortex-ironcore', name='cortex-ironcore', values=tilt_values, set=env_set_overrides))
    k8s_resource('cortex-ironcore-controller-manager', labels=['Cortex-IronCore'])
    # Deploy resources in machines/samples
    k8s_yaml('samples/ironcore/machinepool.yaml')
    k8s_yaml('samples/ironcore/machineclass.yaml')
    k8s_yaml('samples/ironcore/machine.yaml')

if 'pods' in ACTIVE_DEPLOYMENTS:
    print("Activating Cortex Pods bundle")
    k8s_yaml(helm('./helm/bundles/cortex-pods', name='cortex-pods', values=tilt_values, set=env_set_overrides))
    k8s_resource('cortex-pods-controller-manager', labels=['Cortex-Pods'])
    # Deploy example resources
    k8s_yaml('samples/pods/node.yaml')
    k8s_yaml('samples/pods/pod.yaml')
    k8s_resource('test-pod', labels=['Cortex-Pods'])

if 'placement' in ACTIVE_DEPLOYMENTS:
    print("Activating Cortex Placement Shim bundle")
    k8s_yaml(helm('./helm/bundles/cortex-placement-shim', name='cortex-placement-shim', values=tilt_values, set=env_set_overrides))
    local_resource(
        'Placement Shim E2E Tests',
        '/bin/sh -c "kubectl exec deploy/cortex-placement-shim -- /main --e2e-placement-shim"',
        labels=['Cortex-Placement'],
        trigger_mode=TRIGGER_MODE_MANUAL,
        auto_init=False,
    )

########### Dev Dependencies
local('sh helm/sync.sh helm/dev/cortex-prometheus-operator')
k8s_yaml(helm('./helm/dev/cortex-prometheus-operator', name='cortex-prometheus-operator')) # Operator
k8s_resource('cortex-prometheus-operator', labels=['Monitoring'])
k8s_resource(
    new_name='cortex-prometheus',
    port_forwards=[port_forward(3000, 9090)],
    links=[
        link('http://localhost:3000', 'metrics'),
        link('http://localhost:3000/alerts', 'alerts'),
    ],
    objects=['cortex-prometheus:Prometheus:default'],
    labels=['Monitoring'],
)
k8s_resource(
    new_name='cortex-alertmanager',
    objects=['cortex-alertmanager:Alertmanager:default'],
    labels=['Monitoring'],
)

helm_resource(
    'cortex-perses',
    'perses/perses',
    flags=['--values=./tools/perses/values.yaml'],
    port_forwards=[port_forward(5080, 8080, name='perses')],
    links=[link('http://localhost:5080', 'perses dashboard')],
    labels=['Monitoring'],
    resource_deps=['perses'],
)
watch_file('./dashboards')
k8s_yaml(local(' '.join([
    'kubectl create configmap cortex-perses-dashboards',
    '--from-file=./dashboards/',
    '--dry-run=client -o yaml |',
    'kubectl label --local -f - perses.dev/resource=true --dry-run=client -o yaml',
])))
