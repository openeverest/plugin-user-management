import { QueryClient } from '@tanstack/react-query';
import type { ClusterDetailTabProps, PluginRegisterFn } from '@openeverest/plugin-sdk';
import { PluginRoot } from 'components/plugin-root/plugin-root';
import { AccessTab } from 'components/access-tab/access-tab';
import { Messages } from 'components/access-tab/access-tab.messages';

const TAB_PATH = 'access';
// Providers the backend has a user-management engine for. The tab shows
// their databases too where the engine manages them.
const SUPPORTED_PROVIDERS = [
  'percona-server-mongodb',
  'cloudnative-pg',
  'percona-postgresql',
  'provider-altinity-clickhouse',
  'altinity-clickhouse',
  'kserve',
  'mssql',
  'mariadb',
  'percona-xtradb-cluster',
  'valkey',
  'seaweedfs',
  'ducklake',
  'provider-ducklake',
  // The names these providers registered before openeverest/openeverest#4189,
  // which their released versions still use. They can be dropped after GA.
  'provider-cloudnative-pg',
  'provider-percona-postgresql',
  'provider-kserve',
  'provider-seaweedfs',
];

const register: PluginRegisterFn = (api) => {
  const queryClient = new QueryClient();

  const AccessTabExtension = ({ namespace, instanceName }: ClusterDetailTabProps) => (
    <PluginRoot api={api} queryClient={queryClient}>
      <AccessTab namespace={namespace} instanceName={instanceName} />
    </PluginRoot>
  );

  api.registerExtension({
    type: 'clusterDetailTab',
    label: Messages.tabLabel,
    path: TAB_PATH,
    component: AccessTabExtension,
    providers: SUPPORTED_PROVIDERS,
  });
};

export default register;
