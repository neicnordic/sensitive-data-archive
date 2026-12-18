package no.uio.ifi.localega.doa.mq;

import com.google.gson.Gson;
import no.uio.ifi.localega.doa.dto.ExportRequest;
import no.uio.ifi.localega.doa.model.DatasetEventLog;
import no.uio.ifi.localega.doa.services.AAIService;
import no.uio.ifi.localega.doa.services.JsonSchemaValidationService;
import no.uio.ifi.localega.doa.services.MetadataService;
import no.uio.ifi.localega.doa.services.StreamingService;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.mockito.Mock;
import org.mockito.junit.jupiter.MockitoExtension;
import org.springframework.test.util.ReflectionTestUtils;

import java.util.Set;

import static org.mockito.ArgumentMatchers.anyString;
import static org.mockito.Mockito.never;
import static org.mockito.Mockito.verify;
import static org.mockito.Mockito.verifyNoInteractions;
import static org.mockito.Mockito.when;

/**
 * Unit tests for {@link ExportRequestsListener}'s dataset release gate: a dataset-level export
 * request must only stream files once the dataset's latest event is "released". The token used in
 * every test grants access to {@link #DATASET_ID} (mirroring the integration test's visa), so a
 * test failing here proves the release check itself blocked the export, not a missing grant - and
 * a refactor that drops or reorders the release check can't pass unnoticed just because the token
 * was never authorized for the dataset to begin with.
 */
@ExtendWith(MockitoExtension.class)
class ExportRequestsListenerTest {

    private static final String JWT_TOKEN = "header.payload.signature";
    private static final String DATASET_ID = "EGAD00010000919";
    private static final String PUBLIC_KEY = "AABBCCDDEEFFGGHHIIJJ";

    @Mock
    private AAIService aaiService;

    @Mock
    private MetadataService metadataService;

    @Mock
    private StreamingService streamingService;

    @Mock
    private JsonSchemaValidationService jsonSchemaValidationService;

    private ExportRequestsListener listener;

    @BeforeEach
    void setUp() {
        listener = new ExportRequestsListener();
        ReflectionTestUtils.setField(listener, "gson", new Gson());
        ReflectionTestUtils.setField(listener, "aaiService", aaiService);
        ReflectionTestUtils.setField(listener, "metadataService", metadataService);
        ReflectionTestUtils.setField(listener, "streamingService", streamingService);
        ReflectionTestUtils.setField(listener, "jsonSchemaValidationService", jsonSchemaValidationService);
        when(aaiService.getDatasetIds(JWT_TOKEN)).thenReturn(Set.of(DATASET_ID));
    }

    @Test
    void exportDataset_notReleased_doesNotStreamAnyFile() {
        DatasetEventLog registered = new DatasetEventLog();
        registered.setEvent("registered");
        when(metadataService.findLatestByDatasetId(DATASET_ID)).thenReturn(registered);

        listener.listen(exportRequestMessage());

        verify(metadataService, never()).files(anyString()); // file list is never fetched
        verifyNoInteractions(streamingService); // nothing is streamed
    }

    @Test
    void exportDataset_noEventRegisteredYet_doesNotStreamAnyFile() {
        when(metadataService.findLatestByDatasetId(DATASET_ID)).thenReturn(null);

        listener.listen(exportRequestMessage());

        verify(metadataService, never()).files(anyString()); // file list is never fetched
        verifyNoInteractions(streamingService); // nothing is streamed
    }

    private String exportRequestMessage() {
        ExportRequest exportRequest = new ExportRequest(JWT_TOKEN, DATASET_ID, null, PUBLIC_KEY, null, null);
        return new Gson().toJson(exportRequest);
    }
}
