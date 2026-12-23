package io.terrakube.executor.plugin.tfstate.internal;

import io.terrakube.executor.plugin.tfstate.TerraformStatePathService;
import java.net.URI;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.context.annotation.Primary;
import org.springframework.stereotype.Service;

/** Use the executor's API client address for state requests. Keep user-facing links public. */
@Service
@Primary
public final class ClusterStatePathService extends TerraformStatePathService {
    private static final Logger log = LoggerFactory.getLogger(ClusterStatePathService.class);
    private final URI api;

    public ClusterStatePathService(@Value("${io.terrakube.client.url}") URI api) {
        if (api.getHost() == null || api.getUserInfo() != null
                || !("http".equals(api.getScheme()) || "https".equals(api.getScheme()))) {
            throw new IllegalArgumentException("Configure the Terrakube API service URL.");
        }
        this.api = api;
    }

    @Override
    public String getStateHttpBackendPath(String organizationId, String workspaceId) {
        URI endpoint = api.resolve("/tfstate/v1/organization/" + organizationId
                + "/workspace/" + workspaceId + "/backend/terraform.tfstate");
        log.info("HTTP state backend for workspace {} uses {}", workspaceId, endpoint);
        return endpoint.toString();
    }
}
