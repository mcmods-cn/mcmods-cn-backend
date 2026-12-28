package httpapi

// Keep the read-budget fixtures on the same file and location joins as a
// published texture. The assets and blobs are local to the test connection.
const fixtureTextureLocationsSQL = `
create temporary table oss_files as
 select oss_file_id as id,hash as stored_sha256,size_bytes,'minecraft_texture_derived'::text as source,
 'active'::text as status,'trusted_generated'::text as scan_status,'image/png'::text as content_type,
 'https://storage.invalid'::text as api_endpoint from skin_texture_blobs;
alter table oss_files add primary key(id);
create temporary table skin_texture_locations as select hash as blob_hash,oss_file_id as file_id from skin_texture_blobs;
alter table skin_texture_locations add primary key(blob_hash,file_id);
analyze skin_texture_blobs; analyze oss_files; analyze skin_texture_locations;
`
