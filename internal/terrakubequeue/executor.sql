SELECT Timestamp, ResourceAttributes['k8s.pod.name'] AS pod, Body
FROM otel_logs
WHERE ResourceAttributes['k8s.namespace.name'] = 'terrakube'
  AND startsWith(pod, 'job-{{job}}-')
ORDER BY Timestamp
