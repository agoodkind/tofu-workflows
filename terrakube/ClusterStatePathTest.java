package test;

import io.terrakube.executor.plugin.tfstate.TerraformStatePathService;
import io.terrakube.executor.plugin.tfstate.http.HttpTerraformStateImpl;
import java.nio.file.Files;
import java.nio.file.Path;
import org.springframework.context.annotation.AnnotationConfigApplicationContext;

public final class ClusterStatePathTest {
    public static void main(String[] args) throws Exception {
        System.setProperty("io.terrakube.client.url", "http://terrakube-api-service:8080");
        System.setProperty("io.terrakube.api.url", "https://public.example.org");
        try (var context = new AnnotationConfigApplicationContext()) {
            context.register(TerraformStatePathService.class);
            context.scan("io.terrakube.executor.plugin.tfstate.internal");
            context.refresh();

            var paths = context.getBean(TerraformStatePathService.class);
            var backend = HttpTerraformStateImpl.builder().terraformStatePathService(paths).build();
            var root = Files.createTempDirectory("state-override");
            String file = backend.getBackendStateFile("org", "xr11", root.toFile(), "1.13.13");
            String contents = Files.readString(root.resolve(file));
            String address = "http://terrakube-api-service:8080/tfstate/v1/organization/org"
                    + "/workspace/xr11/backend/terraform.tfstate";
            if (!contents.contains("\"" + address + "\"") || contents.contains("public.example.org")) {
                throw new AssertionError("The HTTP backend must use the internal workspace endpoint.");
            }
            String history = paths.getStateJsonPath("org", "xr11", "snapshot");
            if (!history.equals("https://public.example.org/tfstate/v1/organization/org"
                    + "/workspace/xr11/state/snapshot.json")) {
                throw new AssertionError("A browser needs the public state history URL.");
            }
            Files.delete(root.resolve(file));
            Files.delete(root);
        }
    }
}
