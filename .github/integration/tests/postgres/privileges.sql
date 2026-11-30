-- Every privilege on the project's schemas and the objects in them, and every
-- membership in a project role, one per line. A missing ACL is expanded with
-- acldefault() so that an object without explicit grants is listed as well.
WITH ns AS (
    SELECT oid, nspname, nspacl, nspowner FROM pg_namespace
    WHERE nspname IN ('sda', 'local_ega', 'local_ega_download', 'local_ega_ebi')
), objs AS (
    SELECT CASE c.relkind WHEN 'S' THEN 'sequence' WHEN 'v' THEN 'view' ELSE 'table' END AS kind,
           n.nspname || '.' || c.relname AS name,
           coalesce(c.relacl, acldefault(CASE WHEN c.relkind = 'S' THEN 's'::"char" ELSE 'r'::"char" END, c.relowner)) AS acl
    FROM pg_class c JOIN ns n ON n.oid = c.relnamespace
    WHERE c.relkind IN ('r', 'v', 'm', 'S', 'p', 'f')
    UNION ALL
    SELECT 'column', n.nspname || '.' || c.relname || '.' || a.attname, a.attacl
    FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN ns n ON n.oid = c.relnamespace
    WHERE a.attacl IS NOT NULL
    UNION ALL
    SELECT 'function', n.nspname || '.' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')',
           coalesce(p.proacl, acldefault('f', p.proowner))
    FROM pg_proc p JOIN ns n ON n.oid = p.pronamespace
    UNION ALL
    SELECT 'schema', n.nspname, coalesce(n.nspacl, acldefault('n', n.nspowner)) FROM ns n
)
SELECT kind, name, CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE pg_get_userbyid(a.grantee) END, a.privilege_type
FROM objs, aclexplode(acl) a
UNION ALL
SELECT 'member', pg_get_userbyid(m.roleid), pg_get_userbyid(m.member), 'MEMBER'
FROM pg_auth_members m WHERE m.roleid >= 16384;
