export interface SubmitOpts {
    entryPoint?: string;
    parameters?: string[];
    labels?: string;
    // Artifacts to override for the workflow
    // Format: name=s3://bucket/key or name=gcs://bucket/key
    artifacts?: string[];
}

export interface ResubmitOpts {
    parameters?: string[];
    memoized?: boolean;
}

export interface RetryOpts {
    parameters?: string[];
    restartSuccessful?: boolean;
    nodeFieldSelector?: string;
}

export interface ResumeOpts {
    // Complete the waiting suspend nodes this selects; the request fails if none match.
    nodeFieldSelector?: string;
    // Supplied output parameters of those nodes; needs nodeFieldSelector.
    outputParameters?: {[name: string]: string};
    // Lift the workflow's own suspension. Alone, it leaves suspend nodes waiting.
    workflow?: boolean;
}
